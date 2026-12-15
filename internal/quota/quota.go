package quota

import (
	"fmt"
	"sort"
	"time"

	"github.com/joaovescudero/drover/internal/model"
)

const StaleAfter = 5 * time.Hour

const BudgetWindow = 24 * time.Hour

type Caps struct {
	Max5hPct        float64 `json:"max_5h_pct,omitzero"`
	Max7dPct        float64 `json:"max_7d_pct,omitzero"`
	BudgetUSDPerDay float64 `json:"budget_usd_per_day,omitzero"`
}

func (c Caps) Zero() bool { return c == Caps{} }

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

type Window struct {
	Pct      float64   `json:"pct"`
	Known    bool      `json:"known"`
	Max      float64   `json:"max,omitzero"`
	ResetsAt time.Time `json:"resets_at,omitzero"`
	Status   string    `json:"status,omitempty"`
	Blocked  bool      `json:"blocked"`
}

type Budget struct {
	Spent24h float64   `json:"spent_24h"`
	Max      float64   `json:"max"`
	Active   bool      `json:"active"`
	Blocked  bool      `json:"blocked"`
	Until    time.Time `json:"until,omitzero"`
}

const (
	FiveHour = "five_hour"
	SevenDay = "seven_day"
	InBudget = "budget"
)

type State struct {
	Subscription string       `json:"subscription"`
	Source       string       `json:"source"`
	Caps         Caps         `json:"caps"`
	FiveHour     Window       `json:"five_hour"`
	SevenDay     Window       `json:"seven_day"`
	Budget       *Budget      `json:"budget,omitempty"`
	Blocked      bool         `json:"blocked"`
	Window       string       `json:"window,omitempty"`
	Rejected     bool         `json:"rejected,omitempty"`
	Until        time.Time    `json:"until,omitzero"`
	Detail       string       `json:"detail,omitempty"`
	Usage        *model.Usage `json:"usage,omitempty"`
	Spent        []Spend      `json:"spent,omitempty"`
}

type Spend struct {
	At  time.Time `json:"at"`
	USD float64   `json:"usd"`
}

type Input struct {
	Subscription string
	Caps         Caps
	Usage        *model.Usage
	Spent        []Spend
	Now          time.Time
}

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
		return Window{Known: has}
	}
	w.Known, w.ResetsAt = has, at
	if !has {
		w.Pct = 0
	}
	return w
}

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
			st.Detail = fmt.Sprintf("subscription quota exhausted (%s window)", label)
		case w.Max > 0 && w.Known && w.Pct >= w.Max:
			w.Blocked = true
			st.Detail = fmt.Sprintf("configured %s quota (%s) reached: %s used", label, fmtPct(w.Max), fmt.Sprintf("%.0f%%", w.Pct))
		default:
			return
		}
		st.Blocked, st.Window, st.Until = true, name, w.ResetsAt
	}
	block(&st.SevenDay, SevenDay, "7-day")
	block(&st.FiveHour, FiveHour, "5-hour")
	if !st.Blocked && st.Budget != nil && st.Budget.Blocked {
		st.Blocked, st.Window, st.Until = true, InBudget, st.Budget.Until
		st.Detail = fmt.Sprintf("configured daily budget ($%.2f) reached: $%.2f in the last 24h", st.Budget.Max, st.Budget.Spent24h)
	}
	return st
}

func (s State) Message(loc *time.Location) string {
	if !s.Blocked {
		return ""
	}
	if s.Until.IsZero() {
		return s.Detail + ", rechecking periodically"
	}
	if loc == nil {
		loc = time.Local
	}
	return s.Detail + ", resumes at " + s.Until.In(loc).Format("2006-01-02 15:04 MST")
}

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
