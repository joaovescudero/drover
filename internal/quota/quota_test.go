package quota

import (
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/model"
)

func TestCapsMin(t *testing.T) {
	got := Caps{Max5hPct: 90}.Min(Caps{Max5hPct: 80, Max7dPct: 70}).Min(Caps{BudgetUSDPerDay: 20})
	if got != (Caps{Max5hPct: 80, Max7dPct: 70, BudgetUSDPerDay: 20}) {
		t.Fatalf("caps = %+v", got)
	}
	if !(Caps{}).Zero() || (Caps{Max7dPct: 1}).Zero() {
		t.Fatal("zero")
	}
}

func TestEvaluateWindows(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	r5, r7 := now.Add(2*time.Hour), now.Add(72*time.Hour)
	u := func(p5, p7 float64) *model.Usage {
		return &model.Usage{At: now.Add(-time.Minute), Pct: max(p5, p7), HasPct: true,
			FiveHourPct: p5, FiveHourHasPct: true, FiveHourResetsAt: r5, FiveHourStatus: "allowed",
			SevenDayPct: p7, SevenDayHasPct: true, SevenDayResetsAt: r7, SevenDayStatus: "allowed"}
	}
	cases := []struct {
		name    string
		caps    Caps
		u       *model.Usage
		blocked bool
		window  string
		until   time.Time
	}{
		{"below both", Caps{Max5hPct: 90, Max7dPct: 70}, u(50, 60), false, "", time.Time{}},
		{"7d at cap", Caps{Max5hPct: 90, Max7dPct: 70}, u(10, 72), true, model.WindowSevenDay, r7},
		{"5h at cap", Caps{Max5hPct: 90, Max7dPct: 70}, u(90, 10), true, model.WindowFiveHour, r5},
		{"7d cap only", Caps{Max7dPct: 70}, u(99, 10), false, "", time.Time{}},
		{"no caps", Caps{}, u(100, 100), false, "", time.Time{}},
		{"unknown", Caps{Max5hPct: 50}, nil, false, "", time.Time{}},
	}
	for _, c := range cases {
		st := Evaluate(Input{Caps: c.caps, Usage: c.u, Now: now})
		if st.Blocked != c.blocked || st.Window != c.window || !st.Until.Equal(c.until) {
			t.Errorf("%s: %+v", c.name, st)
		}
	}
	st := Evaluate(Input{Caps: Caps{Max7dPct: 70}, Usage: u(10, 72), Now: now})
	if msg := st.Message(); !strings.Contains(msg, "7-day") || !strings.Contains(msg, "70%") || !strings.Contains(msg, "72%") {
		t.Fatalf("msg = %q", msg)
	}
	if !st.SevenDay.Blocked || st.FiveHour.Blocked || st.Source != SourceSubscription {
		t.Fatalf("state = %+v", st)
	}
}

func TestEvaluateExpiredWindow(t *testing.T) {
	now := time.Now()
	u := &model.Usage{At: now.Add(-3 * time.Hour), FiveHourPct: 95, FiveHourHasPct: true, FiveHourResetsAt: now.Add(-time.Minute),
		SevenDayPct: 80, SevenDayHasPct: true, SevenDayResetsAt: now.Add(time.Hour)}
	st := Evaluate(Input{Caps: Caps{Max5hPct: 90, Max7dPct: 70}, Usage: u, Now: now})
	if !st.Blocked || st.Window != model.WindowSevenDay || st.FiveHour.Pct != 0 || st.FiveHour.Blocked {
		t.Fatalf("state = %+v", st)
	}
	st = Evaluate(Input{Caps: Caps{Max5hPct: 90, Max7dPct: 70}, Usage: u, Now: now.Add(2 * time.Hour)})
	if st.Blocked {
		t.Fatalf("state = %+v", st)
	}
	u = &model.Usage{At: now.Add(-6 * time.Hour), SevenDayPct: 80, SevenDayHasPct: true}
	if st := Evaluate(Input{Caps: Caps{Max7dPct: 70}, Usage: u, Now: now}); st.Blocked {
		t.Fatalf("stale reading blocks: %+v", st)
	}
}

func TestEvaluateRejectedAndWarning(t *testing.T) {
	now := time.Now()
	reset := now.Add(time.Hour)
	u := &model.Usage{At: now, Status: "rejected", FiveHourStatus: "rejected", FiveHourResetsAt: reset}
	st := Evaluate(Input{Caps: Caps{Max7dPct: 70}, Usage: u, Now: now})
	if !st.Blocked || !st.Rejected || st.Window != model.WindowFiveHour || !st.Until.Equal(reset) {
		t.Fatalf("state = %+v", st)
	}
	if st := Evaluate(Input{Usage: u, Now: now}); st.Blocked {
		t.Fatalf("state = %+v", st)
	}
	u = &model.Usage{At: now, FiveHourPct: 85, FiveHourHasPct: true, FiveHourStatus: "allowed_warning", FiveHourResetsAt: reset}
	if st := Evaluate(Input{Caps: Caps{Max5hPct: 90}, Usage: u, Now: now}); st.Blocked {
		t.Fatalf("state = %+v", st)
	}
}

func TestEvaluateLegacyUsage(t *testing.T) {
	now := time.Now()
	u := &model.Usage{At: now, Pct: 75, HasPct: true, Window: "seven_day_opus", ResetsAt: now.Add(time.Hour)}
	if st := Evaluate(Input{Caps: Caps{Max7dPct: 70}, Usage: u, Now: now}); !st.Blocked || st.Window != model.WindowSevenDay {
		t.Fatalf("state = %+v", st)
	}
	u = &model.Usage{At: now, Pct: 75, HasPct: true, Window: "five_hour", ResetsAt: now.Add(time.Hour)}
	if st := Evaluate(Input{Caps: Caps{Max7dPct: 70}, Usage: u, Now: now}); st.Blocked || st.SevenDay.Known {
		t.Fatalf("state = %+v", st)
	}
}

func TestEvaluateBudget(t *testing.T) {
	now := time.Now()
	spent := []Spend{{now.Add(-20 * time.Hour), 8}, {now.Add(-2 * time.Hour), 10}, {now.Add(-30 * time.Hour), 50}, {now.Add(-time.Hour), 4}}
	st := Evaluate(Input{Caps: Caps{BudgetUSDPerDay: 20}, Spent: spent, Now: now})
	if !st.Blocked || st.Window != inBudget || st.Source != "budget" || st.Budget.Spent24h != 22 ||
		!st.Until.Equal(now.Add(4*time.Hour)) || !strings.Contains(st.Detail, "$20.00") {
		t.Fatalf("state = %+v budget=%+v", st, st.Budget)
	}
	if st := Evaluate(Input{Caps: Caps{BudgetUSDPerDay: 30}, Spent: spent, Now: now}); st.Blocked {
		t.Fatalf("state = %+v", st)
	}
	u := &model.Usage{At: now, FiveHourPct: 10, FiveHourHasPct: true, FiveHourResetsAt: now.Add(time.Hour)}
	if st := Evaluate(Input{Caps: Caps{BudgetUSDPerDay: 20}, Usage: u, Spent: spent, Now: now}); st.Blocked || st.Budget.Active {
		t.Fatalf("state = %+v", st)
	}
	if st := Evaluate(Input{Caps: Caps{BudgetUSDPerDay: 20}, SpentUnknown: true, Now: now}); !st.Blocked || !st.Until.IsZero() ||
		!strings.Contains(st.Detail, "unknown") {
		t.Fatalf("state = %+v", st)
	}
	if st := Evaluate(Input{Caps: Caps{BudgetUSDPerDay: 20}, Usage: u, SpentUnknown: true, Now: now}); st.Blocked {
		t.Fatalf("state = %+v", st)
	}
}
