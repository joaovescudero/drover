package server

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/quota"
)

// quotaServer starts a server with projects a and b (same subscription
// "shared", ai blocks given) and c (own subscription, no cap).
func quotaServer(t *testing.T, aiA, aiB string) (*Server, *client.Client, *client.Client) {
	t.Helper()
	root := t.TempDir()
	for id, ai := range map[string]string{"a": aiA, "b": aiB, "c": "{}"} {
		dir := filepath.Join(root, "projects", id)
		writeFile(t, filepath.Join(dir, "project.yaml"), "id: "+id+"\ntracker: {type: none}\nai: "+ai+
			"\nrepos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]\n")
		writeFile(t, filepath.Join(dir, "workflow.yaml"), "steps:\n  - {id: refine, type: log, with: {message: hi}}\n")
	}
	adminTok, wTok := strings.Repeat("a", 20), strings.Repeat("w", 20)
	t.Setenv("T_ADMIN_Q", adminTok)
	t.Setenv("T_W1_Q", wTok)
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_ADMIN_Q", Workers: map[string]string{"w1": "osenv:T_W1_Q"}}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	s.leaseWait = time.Millisecond
	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)
	for _, id := range []string{"a", "b", "c"} {
		if _, ok := s.bundle(id); !ok {
			t.Fatalf("%s not loaded: %v", id, s.projects[id].err)
		}
	}
	return s, client.New(ts.URL, adminTok), client.New(ts.URL, wTok)
}

func leaseOne(t *testing.T, w *client.Client, projects ...string) *protocol.Run {
	t.Helper()
	var resp protocol.LeaseResponse
	ok, err := w.Do(context.Background(), "POST", "/api/worker/lease", protocol.LeaseRequest{Projects: projects}, &resp)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return nil
	}
	return resp.Run
}

// TestLeaseQuotaGate: a subscription at its 7-day cap gets no leases (its
// runs stay queued), other projects still lease, and leases come back once
// the blocking window resets.
func TestLeaseQuotaGate(t *testing.T) {
	sub := `{subscription: {id: shared}, quota: {max_7d_pct: 70, max_5h_pct: 90}}`
	s, admin, w := quotaServer(t, sub, `{subscription: {id: shared}}`)
	now := time.Now()
	s.clock = func() time.Time { return now }
	reset := now.Add(48 * time.Hour)
	// the reading comes from b: the subscription's newest reading counts for a too
	s.store.SetUsage("b", &model.Usage{At: now, Pct: 72, HasPct: true, Window: "seven_day", ResetsAt: reset,
		FiveHourPct: 10, FiveHourHasPct: true, FiveHourResetsAt: now.Add(time.Hour),
		SevenDayPct: 72, SevenDayHasPct: true, SevenDayResetsAt: reset})
	ra, _ := s.store.CreateRun("a", "A-1", "t", "", "", protocol.StatusQueued, []byte(`{}`))
	rb, _ := s.store.CreateRun("b", "B-1", "t", "", "", protocol.StatusQueued, []byte(`{}`))
	rc, _ := s.store.CreateRun("c", "C-1", "t", "", "", protocol.StatusQueued, []byte(`{}`))
	if r := leaseOne(t, w, "a", "b", "c"); r == nil || r.ID != rc.ID {
		t.Fatalf("leased %+v, want only the free project's run %s", r, rc.ID)
	}
	if r := leaseOne(t, w, "a", "b", "c"); r != nil {
		t.Fatalf("leased %s of a blocked subscription", r.ID)
	}
	// the project JSON shows why
	var ps []protocol.ProjectInfo
	if _, err := admin.Do(context.Background(), "GET", "/api/projects", nil, &ps); err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if p.ID == "a" {
			q := p.Quota
			if q == nil || !q.Blocked || q.Window != quota.SevenDay || q.Subscription != "shared" || q.SevenDay.Max != 70 ||
				q.SevenDay.Pct != 72 || !q.SevenDay.Blocked || q.FiveHour.Blocked || !strings.Contains(q.Detail, "cota de 7 dias configurada (70%) atingida: 72% usado") {
				t.Fatalf("quota = %+v", q)
			}
		}
	}
	// after the reset the runs lease again, without any action
	now = reset.Add(time.Second)
	got := map[string]bool{}
	for range 2 {
		if r := leaseOne(t, w, "a", "b", "c"); r != nil {
			got[r.ID] = true
		}
	}
	if !got[ra.ID] || !got[rb.ID] {
		t.Fatalf("leased %v after the reset", got)
	}
}

// TestSubscriptionCapsMin: projects sharing a subscription stop at the
// smallest cap; a cap set by only one applies to both.
func TestSubscriptionCapsMin(t *testing.T) {
	s, _, w := quotaServer(t, `{subscription: {id: shared}, quota: {max_5h_pct: 80, max_7d_pct: 60}}`,
		`{subscription: {id: shared}, quota: {max_5h_pct: 90}}`)
	if got := s.subscriptionCaps(s.subscriptionMembers("shared")); got != (quota.Caps{Max5hPct: 80, Max7dPct: 60}) {
		t.Fatalf("caps = %+v", got)
	}
	now := time.Now()
	s.store.SetUsage("a", &model.Usage{At: now, FiveHourPct: 82, FiveHourHasPct: true, FiveHourResetsAt: now.Add(time.Hour)})
	s.store.CreateRun("b", "B-1", "t", "", "", protocol.StatusQueued, []byte(`{}`))
	if r := leaseOne(t, w, "b"); r != nil {
		t.Fatalf("b leased at 82%% with the shared 80%% cap")
	}
}

// TestLeaseBudgetGate: a login without % stops at its USD/day budget.
func TestLeaseBudgetGate(t *testing.T) {
	s, _, w := quotaServer(t, `{provider: command, command: [x], quota: {budget_usd_per_day: 20}}`, `{}`)
	now := time.Now()
	s.clock = func() time.Time { return now }
	r1, _ := s.store.CreateRun("a", "A-1", "t", "", "", protocol.StatusQueued, []byte(`{}`))
	if err := s.store.AddCycleCalls("cy1", "a", "w1", []protocol.UsageRecord{{ID: "u1", CostUSD: 21, At: now.Add(-time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	if r := leaseOne(t, w, "a"); r != nil {
		t.Fatal("leased over the budget")
	}
	now = now.Add(23*time.Hour + time.Minute) // the cost leaves the 24h window
	if r := leaseOne(t, w, "a"); r == nil || r.ID != r1.ID {
		t.Fatalf("leased %+v after the budget window", r)
	}
}

// TestLeaseWithoutQuotaUnchanged: no ai.quota, even a rejected reading does
// not hold leases (the agent's quota wait handles it, as before).
func TestLeaseWithoutQuotaUnchanged(t *testing.T) {
	s, _, w := quotaServer(t, `{}`, `{}`)
	now := time.Now()
	s.store.SetUsage("a", &model.Usage{At: now, Status: "rejected", Pct: 100, HasPct: true, Window: "five_hour", ResetsAt: now.Add(time.Hour)})
	s.store.CreateRun("a", "A-1", "t", "", "", protocol.StatusQueued, []byte(`{}`))
	if r := leaseOne(t, w, "a"); r == nil {
		t.Fatal("no lease without ai.quota")
	}
	if st := s.quotaStates([]string{"a"}, now, true, false); len(st) != 0 {
		t.Fatalf("states = %v", st)
	}
}

// TestHeartbeatSendsQuota: the worker gets the state of capped
// subscriptions, with costs when there is a budget.
func TestHeartbeatSendsQuota(t *testing.T) {
	_, _, w := quotaServer(t, `{quota: {max_7d_pct: 70, budget_usd_per_day: 5}}`, `{}`)
	var resp protocol.HeartbeatResponse
	if _, err := w.Do(context.Background(), "POST", "/api/worker/heartbeat", protocol.HeartbeatRequest{Hostname: "h", Capacity: 1}, &resp); err != nil {
		t.Fatal(err)
	}
	if q := resp.Quota[resp.QuotaSubs["a"]]; q == nil || q.Caps.Max7dPct != 70 || q.Caps.BudgetUSDPerDay != 5 || resp.QuotaSubs["b"] != "" || len(resp.Quota) != 1 {
		t.Fatalf("quota = %+v subs = %+v", resp.Quota, resp.QuotaSubs)
	}
}

// TestAutopilotRespectsQuotaCaps: the autopilot guard also stops at the
// ai.quota window caps (on the subscription's reading) and the fallback
// budget (on the subscription's spend, only for logins without %).
func TestAutopilotRespectsQuotaCaps(t *testing.T) {
	now := time.Now()
	lim := config.AutopilotLimits{MaxUsagePct: 95}
	u := &model.Usage{At: now, Pct: 72, HasPct: true, Window: "seven_day", ResetsAt: now.Add(time.Hour),
		SevenDayPct: 72, SevenDayHasPct: true, SevenDayResetsAt: now.Add(time.Hour)}
	eval := func(c quota.Caps, u *model.Usage, spent ...quota.Spend) quota.State {
		return quota.Evaluate(quota.Input{Caps: c, Usage: u, Spent: spent, Now: now})
	}
	if q := withCaps(lim, eval(quota.Caps{}, u), u, 0, now); !q.ok {
		t.Fatalf("q = %+v", q)
	}
	if q := withCaps(lim, eval(quota.Caps{Max7dPct: 70}, u), u, 0, now); q.ok || q.reason != protocol.ReasonQuota || !q.resetsAt.Equal(u.SevenDayResetsAt) {
		t.Fatalf("q = %+v", q)
	}
	// the subscription's spend (not the project's own cost) trips the ai.quota budget
	over := quota.Spend{At: now.Add(-time.Hour), USD: 12}
	if q := withCaps(config.AutopilotLimits{MaxUsagePct: 95}, eval(quota.Caps{BudgetUSDPerDay: 10}, nil, over), nil, 0, now); q.ok || q.reason != protocol.ReasonQuota ||
		!strings.Contains(q.detail, "US$ 10.00") || q.resetsAt.IsZero() {
		t.Fatalf("q = %+v", q)
	}
	// ... and counts as a known quota, but a login reporting % ignores it
	if q := withCaps(config.AutopilotLimits{MaxUsagePct: 95}, eval(quota.Caps{BudgetUSDPerDay: 10}, nil), nil, 0, now); !q.ok {
		t.Fatalf("q = %+v", q)
	}
	low := &model.Usage{At: now, Pct: 10, HasPct: true, Window: "five_hour", ResetsAt: now.Add(time.Hour)}
	if q := withCaps(lim, eval(quota.Caps{BudgetUSDPerDay: 10}, low, over), low, 0, now); !q.ok {
		t.Fatalf("budget applied to a login with %%: %+v", q)
	}
	// the autopilot's own budget stays on the project's cost
	lim.BudgetUSDPerDay = 5
	if q := withCaps(lim, eval(quota.Caps{}, nil), nil, 6, now); q.ok || !strings.Contains(q.detail, "budget $5.00") {
		t.Fatalf("q = %+v", q)
	}
	// unknown quota stays quota_unknown for the autopilot
	if q := withCaps(config.AutopilotLimits{MaxUsagePct: 95}, eval(quota.Caps{Max5hPct: 50}, nil), nil, 0, now); q.reason != protocol.ReasonQuotaUnknown {
		t.Fatalf("q = %+v", q)
	}
}

// TestSubscriptionUsageMergesMembers: two projects on one subscription
// each carry a different window; the subscription sees both, so the 7-day
// cap still holds leases when the newest reading only has the 5h window.
func TestSubscriptionUsageMergesMembers(t *testing.T) {
	s, _, w := quotaServer(t, `{subscription: {id: shared}, quota: {max_7d_pct: 70}}`, `{subscription: {id: shared}}`)
	now := time.Now()
	s.clock = func() time.Time { return now }
	s.store.SetUsage("a", &model.Usage{At: now.Add(-time.Minute), SevenDayPct: 72, SevenDayHasPct: true, SevenDayResetsAt: now.Add(48 * time.Hour)})
	s.store.SetUsage("b", &model.Usage{At: now, Pct: 20, HasPct: true, Window: "five_hour", FiveHourPct: 20, FiveHourHasPct: true, FiveHourResetsAt: now.Add(time.Hour)})
	u := s.subscriptionUsage([]string{"a", "b"})
	if u == nil || !u.SevenDayHasPct || u.SevenDayPct != 72 || !u.FiveHourHasPct || u.FiveHourPct != 20 {
		t.Fatalf("usage = %+v", u)
	}
	s.store.CreateRun("b", "B-1", "t", "", "", protocol.StatusQueued, []byte(`{}`))
	if r := leaseOne(t, w, "b"); r != nil {
		t.Fatalf("leased %s while the 7-day cap holds", r.ID)
	}
}

// TestSetUsageMergesWindows: a reading with one window keeps the other
// from the stored reading while it is valid.
func TestSetUsageMergesWindows(t *testing.T) {
	s, _, _ := quotaServer(t, `{}`, `{}`)
	now := time.Now()
	s.store.SetUsage("a", &model.Usage{At: now.Add(-time.Minute), SevenDayPct: 72, SevenDayHasPct: true, SevenDayResetsAt: now.Add(time.Hour)})
	s.store.SetUsage("a", &model.Usage{At: now, Pct: 30, HasPct: true, Window: "five_hour", FiveHourPct: 30, FiveHourHasPct: true})
	st, _ := s.store.GetAutopilotState("a")
	if u := st.Usage; u == nil || u.SevenDayPct != 72 || !u.SevenDayHasPct || u.FiveHourPct != 30 || u.Pct != 30 {
		t.Fatalf("usage = %+v", st.Usage)
	}
}
