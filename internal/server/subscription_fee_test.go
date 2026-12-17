package server

import (
	"bytes"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
)

func TestSubscriptionsFeeConflict(t *testing.T) {
	q := usageQuery{From: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC), Loc: time.UTC}
	projects := map[string]usageProject{
		"a":    {SubID: "team", MonthlyUSD: 100},
		"b":    {SubID: "team", MonthlyUSD: 200},
		"c":    {SubID: "team"},
		"d":    {SubID: "solo", MonthlyUSD: 50},
		"e":    {SubID: "solo", MonthlyUSD: 50},
		"zero": {SubID: "zero"},
	}
	cost := map[string]float64{"a": 1, "b": 2, "c": 4, "d": 8}
	subs := subscriptions(projects, cost, q)
	if len(subs) != 2 || subs[0].ID != "solo" || subs[1].ID != "team" {
		t.Fatalf("subs = %+v", subs)
	}
	if s := subs[0]; s.MonthlyUSD != 50 || s.FeeConflict != nil || !slices.Equal(s.Projects, []string{"d", "e"}) || s.CostUSD != 8 {
		t.Fatalf("solo = %+v", s)
	}
	if s := subs[1]; s.MonthlyUSD != 200 || !slices.Equal(s.FeeConflict, []float64{100, 200}) || !slices.Equal(s.Projects, []string{"a", "b"}) || s.CostUSD != 3 {
		t.Fatalf("team = %+v", s)
	}
	q.Project = "a"
	subs = subscriptions(projects, cost, q)
	if len(subs) != 1 || subs[0].ID != "team" || len(subs[0].Projects) != 2 || len(subs[0].FeeConflict) != 2 {
		t.Fatalf("filtered = %+v", subs)
	}
}

func writeFeeProject(t *testing.T, root, id, ai string) {
	t.Helper()
	dir := filepath.Join(root, "projects", id)
	writeFile(t, filepath.Join(dir, "project.yaml"), "id: "+id+"\ntracker: {type: none}\nrepos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]\nai: "+ai+"\n")
	writeFile(t, filepath.Join(dir, "workflow.yaml"), "steps:\n  - {id: hello, type: log, with: {message: hi}}\n")
}

func TestSubscriptionFeeMismatch(t *testing.T) {
	e := newErrEnv(t, enabledReports(10))
	e.s.cfg.ErrorReports.ConfigGrace = config.Duration(20 * time.Millisecond)
	writeFeeProject(t, e.root, "fa", "{subscription: {id: team, monthly_usd: 100}}")
	writeFeeProject(t, e.root, "fb", "{subscription: {id: team, monthly_usd: 200}}")
	writeFeeProject(t, e.root, "fc", "{subscription: {id: team}}")
	writeFeeProject(t, e.root, "fd", "{subscription: {id: other, monthly_usd: 30}}")
	writeFeeProject(t, e.root, "fe", "{subscription: {id: other, monthly_usd: 30}}")
	const msg = "ai.subscription.id team: projects declare different monthly_usd (fa=100, fb=200); the usage report uses 200. Set the same value in all of them (or only in one)"

	var logs bytes.Buffer
	e.s.log = slog.New(slog.NewTextHandler(&logs, nil))
	if got := e.s.loadProjects(); len(got) != 0 {
		t.Fatalf("reported before grace: %+v", got)
	}
	warnings := func() map[string]string {
		t.Helper()
		var ps []protocol.ProjectInfo
		if _, err := e.admin.Do(e.ctx, "GET", "/api/projects", nil, &ps); err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, p := range ps {
			if p.SubscriptionWarning != "" {
				out[p.ID] = p.SubscriptionWarning
			}
			if p.Version == "" {
				t.Errorf("project %s not loaded: %+v", p.ID, p)
			}
		}
		return out
	}
	if w := warnings(); len(w) != 2 || w["fa"] != msg || w["fb"] != msg {
		t.Fatalf("warnings = %+v", w)
	}
	advanceClock(e.s, 30*time.Millisecond)
	got := e.s.loadProjects()
	var projects []string
	for _, r := range got {
		if r.Op != "subscription_fee" || r.Kind != reportProcess || r.Message != msg {
			t.Fatalf("report = %+v", r)
		}
		projects = append(projects, r.Project)
	}
	slices.Sort(projects)
	if !slices.Equal(projects, []string{"fa", "fb"}) {
		t.Fatalf("reports = %+v", got)
	}
	if got := e.s.loadProjects(); len(got) != 0 {
		t.Fatalf("reported again: %+v", got)
	}

	if n := strings.Count(logs.String(), "different monthly_usd"); n != 1 || !strings.Contains(logs.String(), "subscription=team") || !strings.Contains(logs.String(), "fa=100, fb=200") {
		t.Fatalf("logs (%d):\n%s", n, logs.String())
	}

	writeFeeProject(t, e.root, "fb", "{subscription: {id: team, monthly_usd: 100}}")
	e.s.reloadProjects()
	if w := warnings(); len(w) != 0 {
		t.Fatalf("warnings after fix = %+v", w)
	}

	writeFeeProject(t, e.root, "fb", "{subscription: {id: team, monthly_usd: 200}}")
	if got := e.s.loadProjects(); len(got) != 0 {
		t.Fatalf("recurring mismatch reported before a new grace: %+v", got)
	}
	advanceClock(e.s, 30*time.Millisecond)
	if got := e.s.loadProjects(); len(got) != 2 {
		t.Fatalf("recurring mismatch not reported again: %+v", got)
	}

	writeFeeProject(t, e.root, "fb", "{subscription: {id: team, monthly_usd: 300}}")
	e.s.reloadProjects()
	advanceClock(e.s, 30*time.Millisecond)
	if got := e.s.loadProjects(); len(got) != 2 {
		t.Fatalf("new mismatch not reported: %+v", got)
	}

	writeFile(t, filepath.Join(e.root, "projects", "fb", "project.yaml"), "id: fb\nnot valid: [\n")
	e.s.reloadProjects()
	if w := warnings(); len(w) != 2 || w["fb"] == "" {
		t.Fatalf("invalid project should keep its last good bundle: %+v", w)
	}
}
