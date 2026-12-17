package quota

import (
	"fmt"
	"sort"
	"time"

	"github.com/joaovescudero/drover/internal/model"
)

const BudgetWindow = 24 * time.Hour

type Caps struct {
	Max5hPct        float64 `yaml:"max_5h_pct" json:"max_5h_pct"`
	Max7dPct        float64 `yaml:"max_7d_pct" json:"max_7d_pct"`
	BudgetUSDPerDay float64 `yaml:"budget_usd_per_day" json:"budget_usd_per_day"`
}

func (c Caps) Validate() error {
	for _, f := range []struct {
		name string
		v    float64
	}{{"max_5h_pct", c.Max5hPct}, {"max_7d_pct", c.Max7dPct}} {
		if f.v < 0 || f.v > 100 {
			return fmt.Errorf("%s: must be in (0,100] (0 or absent = no cap), got %g", f.name, f.v)
		}
	}
	if c.BudgetUSDPerDay < 0 {
		return fmt.Errorf("budget_usd_per_day: must be >= 0, got %g", c.BudgetUSDPerDay)
	}
	return nil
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

const inBudget = "budget"

const (
	SourceSubscription = "subscription"
	SourceBudget       = "budget"
	SourceUnknown      = "unknown"
)

func Expired(u *model.Usage, resetsAt, now time.Time) bool {
	if resetsAt.IsZero() {
		return !u.Fresh(now)
	}
	return !now.Before(resetsAt)
}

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
	SpentUnknown bool         `json:"spent_unknown,omitempty"`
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
	SpentUnknown bool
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
		if !has && u.Window == model.WindowFiveHour && u.HasPct {
			w.Pct, has = u.Pct, true
			if at.IsZero() {
				at = u.ResetsAt
			}
			if w.Status == "" {
				w.Status = u.Status
			}
		}
	}
	if Expired(u, at, now) {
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
	st := State{Subscription: in.Subscription, Source: SourceUnknown, Caps: in.Caps, Usage: in.Usage, Spent: in.Spent, SpentUnknown: in.SpentUnknown}
	st.FiveHour = window(in.Usage, false, now)
	st.SevenDay = window(in.Usage, true, now)
	st.FiveHour.Max, st.SevenDay.Max = in.Caps.Max5hPct, in.Caps.Max7dPct
	hasPct := in.Usage != nil && (in.Usage.HasPct || in.Usage.FiveHourHasPct || in.Usage.SevenDayHasPct)
	if hasPct {
		st.Source = SourceSubscription
	}
	if in.Caps.BudgetUSDPerDay > 0 {
		b := &Budget{Max: in.Caps.BudgetUSDPerDay, Active: !hasPct}
		b.Spent24h, b.Until = spent(in.Spent, in.Caps.BudgetUSDPerDay, now)
		if !hasPct {
			st.Source = SourceBudget
		}
		if b.Active && (in.SpentUnknown || b.Spent24h >= b.Max) {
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
		case w.Status == model.UsageRejected:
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
	block(&st.SevenDay, model.WindowSevenDay, "7-day")
	block(&st.FiveHour, model.WindowFiveHour, "5-hour")
	if !st.Blocked && st.Budget != nil && st.Budget.Blocked {
		st.Blocked, st.Window, st.Until = true, inBudget, st.Budget.Until
		st.Detail = fmt.Sprintf("configured daily budget ($%.2f) reached: $%.2f in the last 24h", st.Budget.Max, st.Budget.Spent24h)
		if in.SpentUnknown {
			st.Detail = fmt.Sprintf("configured daily budget ($%.2f): spending of the last 24h unknown (could not read costs)", st.Budget.Max)
		}
	}
	return st
}

func (s State) Message() string {
	if !s.Blocked {
		return ""
	}
	if s.Until.IsZero() {
		return s.Detail + ", rechecking periodically"
	}
	return s.Detail + ", resumes at " + s.Until.Local().Format("2006-01-02 15:04 MST")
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
