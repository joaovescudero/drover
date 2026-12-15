// Package quota evaluates the usage caps of a provider subscription/login
// (ai.quota): separate % caps for the 5-hour and 7-day windows and a USD/day
// fallback for logins without a % reading. The server uses it to hold back
// leases and the worker engine to hold the next agent step of running runs.
package quota

import (
	"fmt"
	"sort"
	"time"

	"github.com/joaovescudero/drover/internal/model"
)

// StaleAfter is how long a window reading without a reset time is trusted.
const StaleAfter = 5 * time.Hour

// BudgetWindow is the rolling window of the USD budget.
const BudgetWindow = 24 * time.Hour

// Caps are the effective limits of a subscription. Zero = no limit.
type Caps struct {
	Max5hPct        float64 `json:"max_5h_pct,omitzero"`
	Max7dPct        float64 `json:"max_7d_pct,omitzero"`
	BudgetUSDPerDay float64 `json:"budget_usd_per_day,omitzero"`
}

// Zero reports whether no cap is set.
func (c Caps) Zero() bool { return c == Caps{} }

// Min combines the caps of two projects on one subscription: per field,
// the smallest value > 0.
func (c Caps) Min(o Caps) Caps {
	m := func(a, b float64) float64 {
		switch {
		case a <= 0:
			return b
		case b <= 0:
			return a
		}
		return min(a, b)
	}
	return Caps{m(c.Max5hPct, o.Max5hPct), m(c.Max7dPct, o.Max7dPct), m(c.BudgetUSDPerDay, o.BudgetUSDPerDay)}
}

// Window is the state of one usage window.
type Window struct {
	Pct      float64   `json:"pct"`
	Known    bool      `json:"known"` // a valid % reading (an expired one counts as 0%)
	Max      float64   `json:"max,omitzero"`
	ResetsAt time.Time `json:"resets_at,omitzero"`
	Status   string    `json:"status,omitempty"`
	Blocked  bool      `json:"blocked"`
}

// Budget is the state of the USD/day fallback.
type Budget struct {
	Spent24h float64 `json:"spent_24h"`
	Max      float64 `json:"max"`
	// Active is false when the login reports % (the budget is only the
	// fallback for logins without it).
	Active  bool      `json:"active"`
	Blocked bool      `json:"blocked"`
	Until   time.Time `json:"until,omitzero"`
}

// Window names (State.Window).
const (
	FiveHour = "five_hour"
	SevenDay = "seven_day"
	InBudget = "budget"
)

// State is the quota status of a subscription.
type State struct {
	Subscription string `json:"subscription"`
	// Source is what the decision is based on: subscription (a % reading),
	// budget (USD/day, no % reading) or unknown.
	Source   string  `json:"source"`
	Caps     Caps    `json:"caps"`
	FiveHour Window  `json:"five_hour"`
	SevenDay Window  `json:"seven_day"`
	Budget   *Budget `json:"budget,omitempty"`
	Blocked  bool    `json:"blocked"`
	// Window is the window that blocks (five_hour | seven_day | budget).
	Window string `json:"window,omitempty"`
	// Rejected: the provider reported the window exhausted (not a cap).
	Rejected bool `json:"rejected,omitempty"`
	// Until is when the blocking window resets (zero: unknown, re-evaluate).
	Until  time.Time `json:"until,omitzero"`
	Detail string    `json:"detail,omitempty"`
	// Usage is the reading the state was computed from.
	Usage *model.Usage `json:"usage,omitempty"`
	// Spent are the (at, usd) costs of the subscription in the budget window,
	// oldest first; only sent to workers so they can re-evaluate the budget.
	Spent []Spend `json:"spent,omitempty"`
}

// Spend is one cost of the subscription.
type Spend struct {
	At  time.Time `json:"at"`
	USD float64   `json:"usd"`
}

// Input is what Evaluate needs.
type Input struct {
	Subscription string
	Caps         Caps
	Usage        *model.Usage
	Spent        []Spend // costs in (now-24h, now], any order
	Now          time.Time
}

// window extracts one window from a reading, falling back to the legacy
// fields (Pct/ResetsAt) when the reading names that window.
func window(u *model.Usage, seven bool, now time.Time) Window {
	var w Window
	if u == nil {
		return w
	}
	var has bool
	var at time.Time
	if seven {
		w.Pct, has, at, w.Status = u.SevenDayPct, u.SevenDayHasPct, u.SevenDayResetsAt, u.SevenDayStatus
		if !has && model.IsSevenDay(u.Window) && u.HasPct {
			w.Pct, has, at = u.Pct, true, u.ResetsAt
			if w.Status == "" {
				w.Status = u.Status
			}
		}
	} else {
		w.Pct, has, at, w.Status = u.FiveHourPct, u.FiveHourHasPct, u.FiveHourResetsAt, u.FiveHourStatus
		if !has && u.Window == FiveHour && u.HasPct {
			w.Pct, has = u.Pct, true
			if at.IsZero() {
				at = u.ResetsAt
			}
			if w.Status == "" {
				w.Status = u.Status
			}
		}
	}
	expired := (!at.IsZero() && !now.Before(at)) || (at.IsZero() && now.Sub(u.At) > StaleAfter)
	if expired {
		// After its reset the window counts as 0% until a new reading.
		return Window{Known: has}
	}
	w.Known, w.ResetsAt = has, at
	if !has {
		w.Pct = 0
	}
	return w
}

// Evaluate decides whether the subscription is held back for runs: a %
// window at or above its cap, a window the provider rejected (only when a
// cap is set: without ai.quota runs behave as before), or, for logins
// without a % reading, the USD spent in the last 24h at or above the
// budget. An unknown quota never blocks runs.
func Evaluate(in Input) State {
	now := in.Now
	st := State{Subscription: in.Subscription, Source: "unknown", Caps: in.Caps, Usage: in.Usage}
	st.FiveHour = window(in.Usage, false, now)
	st.SevenDay = window(in.Usage, true, now)
	st.FiveHour.Max, st.SevenDay.Max = in.Caps.Max5hPct, in.Caps.Max7dPct
	hasPct := in.Usage != nil && (in.Usage.HasPct || in.Usage.FiveHourHasPct || in.Usage.SevenDayHasPct)
	if hasPct {
		st.Source = "subscription"
	}
	if in.Caps.BudgetUSDPerDay > 0 {
		b := &Budget{Max: in.Caps.BudgetUSDPerDay, Active: !hasPct}
		b.Spent24h, b.Until = spent(in.Spent, in.Caps.BudgetUSDPerDay, now)
		if !hasPct {
			st.Source = "budget"
		}
		if b.Active && b.Spent24h >= b.Max {
			b.Blocked = true
		} else {
			b.Until = time.Time{}
		}
		st.Budget = b
	}
	if in.Caps.Zero() {
		return st
	}
	block := func(w *Window, name, label string) {
		if st.Blocked {
			return
		}
		switch {
		case w.Status == "rejected":
			w.Blocked, st.Rejected = true, true
			st.Detail = fmt.Sprintf("cota da assinatura esgotada (janela de %s)", label)
		case w.Max > 0 && w.Known && w.Pct >= w.Max:
			w.Blocked = true
			st.Detail = fmt.Sprintf("cota de %s configurada (%s) atingida: %s usado", label, fmtPct(w.Max), fmt.Sprintf("%.0f%%", w.Pct))
		default:
			return
		}
		st.Blocked, st.Window, st.Until = true, name, w.ResetsAt
	}
	block(&st.SevenDay, SevenDay, "7 dias")
	block(&st.FiveHour, FiveHour, "5 horas")
	if !st.Blocked && st.Budget != nil && st.Budget.Blocked {
		st.Blocked, st.Window, st.Until = true, InBudget, st.Budget.Until
		st.Detail = fmt.Sprintf("orçamento diário configurado (US$ %.2f) atingido: US$ %.2f nas últimas 24h", st.Budget.Max, st.Budget.Spent24h)
	}
	return st
}

// Message is the detail with when it resumes, for the run's waiting message.
func (s State) Message(loc *time.Location) string {
	if !s.Blocked {
		return ""
	}
	if s.Until.IsZero() {
		return s.Detail + ", reavaliando periodicamente"
	}
	if loc == nil {
		loc = time.Local
	}
	return s.Detail + ", retoma em " + s.Until.In(loc).Format("02/01/2006 15:04 MST")
}

// spent sums the costs within the budget window and, when the total is at
// or above max, finds when enough of the oldest costs leave the window for
// the total to drop below it.
func spent(costs []Spend, max float64, now time.Time) (float64, time.Time) {
	from := now.Add(-BudgetWindow)
	var in []Spend
	total := 0.0
	for _, c := range costs {
		if c.At.After(from) && !c.At.After(now) {
			in = append(in, c)
			total += c.USD
		}
	}
	if total < max {
		return total, time.Time{}
	}
	sort.Slice(in, func(i, j int) bool { return in[i].At.Before(in[j].At) })
	left := total
	for _, c := range in {
		left -= c.USD
		if left < max {
			return total, c.At.Add(BudgetWindow)
		}
	}
	return total, time.Time{}
}

func fmtPct(v float64) string {
	if v == float64(int64(v)) {
		return fmt.Sprintf("%d%%", int64(v))
	}
	return fmt.Sprintf("%.1f%%", v)
}
