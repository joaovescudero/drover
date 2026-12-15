package server

import (
	"math"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/store"
)

func TestParseUsageQuery(t *testing.T) {
	now := time.Date(2026, 12, 6, 2, 0, 0, 0, time.UTC) // Dec 5, 23:00 in São Paulo
	q, err := parseUsageQuery(httptest.NewRequest("GET", "/api/usage?tz=America/Sao_Paulo", nil), now)
	if err != nil {
		t.Fatal(err)
	}
	if got := q.From.Format(time.DateOnly); got != "2026-11-06" || q.To.Format(time.DateOnly) != "2026-12-06" || q.days() != 30 {
		t.Fatalf("default range = %s..%s (%d days)", got, q.To, q.days())
	}
	for _, bad := range []string{"from=2026-12-07&to=2026-12-01", "from=12/01/2026", "tz=Nowhere/City", "from=2020-01-01&to=2026-01-01"} {
		if _, err := parseUsageQuery(httptest.NewRequest("GET", "/api/usage?"+bad, nil), now); err == nil {
			t.Fatalf("%s: want error", bad)
		}
	}
}

func TestBuildUsageReport(t *testing.T) {
	loc := time.UTC
	day := func(d, h int) time.Time { return time.Date(2026, 12, d, h, 0, 0, 0, loc) }
	q := usageQuery{From: day(1, 0), To: day(4, 0), Loc: loc}
	prev := day(1, 0).AddDate(0, 0, -3)
	rows := []store.UsageRow{
		{RunID: "r1", Project: "acme", WorkerID: "w1", Step: "refine", Provider: "claude-code", Model: "opus", InputTokens: 100, OutputTokens: 10, CostUSD: 2, Measured: true, At: day(1, 9), TaskKey: "AC-1", Status: "running"},
		{RunID: "r1", Project: "acme", WorkerID: "w2", Step: "implement", Provider: "claude-code", Model: "sonnet", CacheReadTokens: 1000, CostUSD: 1, Measured: true, At: day(3, 9), TaskKey: "AC-1", Status: "running"},
		{RunID: "r2", Project: "beta", WorkerID: "w1", Step: "implement", Provider: "command", At: day(2, 9), TaskKey: "BE-1"},
		{RunID: "r3", Project: "beta", WorkerID: "w1", CostUSD: 4, Measured: true, Legacy: true, At: day(2, 10), TaskKey: "BE-2"},
		{CycleID: "c1", Project: "acme", WorkerID: "w1", Step: "autopilot", Provider: "claude-code", Model: "haiku", CostUSD: 0.5, Measured: true, At: day(2, 11)},
		{RunID: "r0", Project: "acme", WorkerID: "w1", CostUSD: 7, Measured: true, At: day(1, 0).Add(-time.Hour)}, // previous period
	}
	projects := map[string]usageProject{
		"acme": {Name: "Acme", Provider: "claude-code", SubID: "team", MonthlyUSD: 100},
		"beta": {Name: "Beta", Provider: "claude-code", SubID: "team", MonthlyUSD: 100},
	}
	rep := buildUsageReport(rows, q, prev, projects, map[string]string{"w1": "mac"})
	if rep.Total.CostUSD != 7.5 || rep.Total.Runs != 3 || rep.Total.Cycles != 1 || rep.Total.Unmeasured != 1 || rep.Total.Legacy != 1 ||
		rep.Total.InputTokens != 100 || rep.Total.CacheReadTokens != 1000 {
		t.Fatalf("total = %+v", rep.Total)
	}
	if rep.Previous.CostUSD != 7 || rep.Previous.Runs != 1 {
		t.Fatalf("previous = %+v", rep.Previous)
	}
	if len(rep.Projects) != 2 || rep.Projects[0].Key != "beta" || rep.Projects[0].Label != "Beta" || rep.Projects[1].Runs != 1 || rep.Projects[1].Cycles != 1 {
		t.Fatalf("projects = %+v", rep.Projects)
	}
	if rep.Workers[0].Key != "w1" || rep.Workers[0].Label != "mac" || rep.Workers[0].Runs != 3 {
		t.Fatalf("workers = %+v", rep.Workers)
	}
	// The legacy row takes the project's provider, with no model.
	if rep.Providers[0].Key != "claude-code/" || rep.Providers[0].CostUSD != 4 {
		t.Fatalf("providers = %+v", rep.Providers)
	}
	if len(rep.Series) != 3 || rep.Series[0].CostUSD != 2 || rep.Series[1].CostUSD != 4.5 || rep.Series[2].CostUSD != 1 {
		t.Fatalf("series = %+v", rep.Series)
	}
	if rep.Tasks[0].TaskKey != "BE-2" || rep.Tasks[1].RunID != "r1" || len(rep.Tasks[1].Steps) != 2 || len(rep.Tasks[1].Workers) != 2 || !rep.Tasks[1].At.Equal(day(3, 9)) {
		t.Fatalf("tasks = %+v", rep.Tasks)
	}
	// Both projects share one fee: 3 days of $100/month.
	if len(rep.Subscriptions) != 1 || len(rep.Subscriptions[0].Projects) != 2 || rep.Subscriptions[0].CostUSD != 7.5 ||
		math.Abs(rep.Subscriptions[0].FeeUSD-100*3/daysPerMonth) > 1e-9 {
		t.Fatalf("subscriptions = %+v", rep.Subscriptions)
	}

	// Filters narrow everything but the options and the subscription value.
	q.Worker, q.Provider = "w1", "claude-code/opus"
	rep = buildUsageReport(rows, q, prev, projects, nil)
	if rep.Total.CostUSD != 2 || len(rep.Tasks) != 1 || len(rep.Options.Workers) != 2 || rep.Subscriptions[0].CostUSD != 7.5 {
		t.Fatalf("filtered = %+v", rep)
	}
	// A breakdown ignores its own filter: the providers list shows every
	// model w1 used, the workers list every worker that used opus (only w1).
	if len(rep.Workers) != 1 || rep.Workers[0].Key != "w1" || len(rep.Providers) != 4 || len(rep.Projects) != 1 {
		t.Fatalf("breakdowns = %+v / %+v / %+v", rep.Workers, rep.Providers, rep.Projects)
	}
	// Past 92 days the series is weekly, starting on a Monday.
	q = usageQuery{From: day(1, 0).AddDate(0, -4, 0), To: day(4, 0), Loc: loc}
	rep = buildUsageReport(nil, q, q.From, projects, nil)
	if rep.Bucket != "week" || rep.Series[0].Start.Weekday() != time.Monday || len(rep.Tasks) != 0 {
		t.Fatalf("weekly = %s %v", rep.Bucket, rep.Series[0].Start)
	}
}
