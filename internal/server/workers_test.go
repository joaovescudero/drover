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
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/worker"
)

// TestWorkerSettingsRoundTrip: settings saved from the admin API reach the
// worker in its heartbeat and come back as its effective config, with host
// stats; bad input is refused and DELETE goes back to worker.yaml.
func TestWorkerSettingsRoundTrip(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "projects", "alpha")
	writeFile(t, filepath.Join(proj, "project.yaml"), `
id: alpha
tracker: {type: none}
intake: {enabled: false}
repos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]
`)
	writeFile(t, filepath.Join(proj, "workflow.yaml"), "steps:\n  - {id: gate, type: approval}\n")
	adminTok, wTok := strings.Repeat("a", 20), strings.Repeat("w", 20)
	t.Setenv("T_ADMIN_WS", adminTok)
	t.Setenv("T_WK_WS", wTok)
	writeFile(t, filepath.Join(root, "wk", "secrets", "alpha.env"), "T=ghtoken\n")
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_ADMIN_WS", Workers: map[string]string{"wk": "osenv:T_WK_WS", "idle": "osenv:T_WK_WS2"}}
	t.Setenv("T_WK_WS2", strings.Repeat("z", 20))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := New(cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.bundle("alpha"); !ok {
		t.Fatalf("bundle not loaded: %v", s.projects["alpha"].err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wk, err := worker.New(&worker.Config{Server: ts.URL, Token: "osenv:T_WK_WS", Name: "wk",
		DataDir: filepath.Join(root, "wk"), Capacity: 5, HeartbeatInterval: 50 * time.Millisecond}, log)
	if err != nil {
		t.Fatal(err)
	}
	go wk.Run(ctx)
	admin := client.New(ts.URL, adminTok)
	get := func(id string) protocol.Worker {
		t.Helper()
		var ws []protocol.Worker
		if _, err := admin.Do(ctx, "GET", "/api/workers", nil, &ws); err != nil {
			t.Fatal(err)
		}
		for _, w := range ws {
			if w.ID == id {
				return w
			}
		}
		t.Fatalf("worker %s not listed in %+v", id, ws)
		return protocol.Worker{}
	}
	waitFor(t, 10*time.Second, "first heartbeat with stats", func() bool {
		w := get("wk")
		return w.Online && w.Stats != nil && w.Config != nil
	})
	w := get("wk")
	if w.Base.Capacity != 5 || w.Config.Capacity != 5 || !w.Applied || w.Stats.Cores == 0 {
		t.Fatalf("before settings: %+v base=%+v cfg=%+v", w, w.Base, w.Config)
	}
	if idle := get("idle"); idle.Online || idle.Config != nil {
		t.Fatalf("configured worker that never connected: %+v", idle)
	}

	three, one, no := 3, 1, false
	ps := []string{"alpha"}
	good := protocol.WorkerSettings{Capacity: &three, AgentSlots: &one, KeepAwake: &no, Projects: &ps,
		Skills:     []protocol.Skill{{Name: "house-style", Description: "Follow the house style: short commits", Body: "Write short commits."}},
		MCPServers: map[string]config.MCPServer{"docs": {Type: "http", URL: "https://example.test/mcp"}}}
	for name, bad := range map[string]protocol.WorkerSettings{
		"capacity":    {Capacity: new(int)},
		"project":     {Projects: &[]string{"nope"}},
		"skill name":  {Skills: []protocol.Skill{{Name: "Bad Name", Description: "x", Body: "y"}}},
		"skill body":  {Skills: []protocol.Skill{{Name: "ok", Description: "x"}}},
		"mcp missing": {MCPServers: map[string]config.MCPServer{"m": {Type: "http"}}},
	} {
		if _, err := admin.Do(ctx, "PUT", "/api/workers/wk/settings", bad, nil); err == nil {
			t.Errorf("%s: bad settings accepted", name)
		}
	}
	if _, err := admin.Do(ctx, "PUT", "/api/workers/ghost/settings", good, nil); err == nil {
		t.Error("unknown worker: want 404")
	}
	var saved protocol.WorkerSettings
	if _, err := admin.Do(ctx, "PUT", "/api/workers/wk/settings", good, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Version == "" {
		t.Fatal("saved settings carry no version")
	}
	waitFor(t, 10*time.Second, "worker to apply settings", func() bool { return get("wk").Applied })
	w = get("wk")
	c := w.Config
	if c.Capacity != 3 || c.AgentSlots != 1 || c.KeepAwake || strings.Join(c.Projects, ",") != "alpha" ||
		strings.Join(c.Skills, ",") != "house-style" || strings.Join(c.MCPServers, ",") != "docs" || w.Capacity != 3 {
		t.Fatalf("effective config: %+v (capacity column %d)", c, w.Capacity)
	}
	if w.Base.Capacity != 5 {
		t.Fatalf("base must stay worker.yaml: %+v", w.Base)
	}

	if _, err := admin.Do(ctx, "DELETE", "/api/workers/wk/settings", nil, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "worker back on worker.yaml", func() bool {
		w := get("wk")
		return w.Applied && w.Config.Capacity == 5 && w.Config.SettingsVersion == ""
	})
}

func statsAt(at time.Time) *protocol.HostStats {
	cpu := 10.0
	return &protocol.HostStats{At: at, CPUPct: &cpu, MemUsed: 1, MemTotal: 2}
}

// checkServerTime asserts smp.At was taken by the server between before and
// after, whatever the worker reported.
func checkServerTime(t *testing.T, smp protocol.StatSample, before, after time.Time) {
	t.Helper()
	if smp.At.Before(before) || smp.At.After(after) || smp.At.Location() != time.UTC {
		t.Fatalf("sample at %v, want server time in [%v, %v] UTC", smp.At, before, after)
	}
}

func TestWorkerHistoryUsesServerTime(t *testing.T) {
	for _, off := range []time.Duration{-time.Hour, time.Hour} {
		var h workerHistory
		before := time.Now().UTC()
		h.add("w", statsAt(before.Add(off)))
		after := time.Now().UTC()
		got := h.get("w")
		if len(got) != 1 {
			t.Fatalf("offset %v: %d samples, want 1", off, len(got))
		}
		checkServerTime(t, got[0], before, after)
		if got[0].Mem != 50 || got[0].CPU == nil || *got[0].CPU != 10 {
			t.Fatalf("offset %v: sample %+v", off, got[0])
		}
	}
}

func TestWorkerHistoryClockMovesBack(t *testing.T) {
	var h workerHistory
	at := time.Now().UTC()
	h.add("w", statsAt(at))
	before := time.Now().UTC()
	h.add("w", statsAt(at.Add(-10*time.Minute)))
	after := time.Now().UTC()
	got := h.get("w")
	if len(got) != 2 {
		t.Fatalf("%d samples, want 2", len(got))
	}
	checkServerTime(t, got[1], before, after)
}

func TestWorkerHistoryDedup(t *testing.T) {
	var h workerHistory
	at := time.Now().Add(-time.Hour)
	h.add("a", statsAt(at))
	h.add("a", statsAt(at.UTC())) // same instant, other location
	if n := len(h.get("a")); n != 1 {
		t.Fatalf("repeated sample: %d samples, want 1", n)
	}
	h.add("a", statsAt(at.Add(15*time.Second)))
	if n := len(h.get("a")); n != 2 {
		t.Fatalf("new sample: %d samples, want 2", n)
	}
	h.add("b", statsAt(at))
	if n := len(h.get("b")); n != 1 {
		t.Fatalf("other worker: %d samples, want 1", n)
	}
}

func TestWorkerHistoryZeroAt(t *testing.T) {
	var h workerHistory
	h.add("w", statsAt(time.Time{}))
	h.add("w", statsAt(time.Time{}))
	if n := len(h.get("w")); n != 2 {
		t.Fatalf("%d samples, want 2", n)
	}
	h.add("w", nil)
	if n := len(h.get("w")); n != 2 {
		t.Fatalf("nil stats stored: %d samples", n)
	}
}

func TestWorkerHistoryTrim(t *testing.T) {
	var h workerHistory
	at := time.Now()
	for i := range historyLen + 5 {
		h.add("w", statsAt(at.Add(time.Duration(i)*time.Second)))
	}
	if n := len(h.get("w")); n != historyLen {
		t.Fatalf("%d samples, want %d", n, historyLen)
	}
}

func TestValidateSkillSources(t *testing.T) {
	ok := []protocol.Skill{
		{Name: "pack", Source: &config.SkillSource{Type: "command", Run: "npx -y skills add o/r -a claude-code -y"}},
		{Name: "repo", Description: "note", Source: &config.SkillSource{Type: "git", URL: "https://github.com/o/r.git", Path: "skills/"}},
		{Name: "ssh", Source: &config.SkillSource{Type: "git", URL: "git@github.com:o/r.git", Ref: "v1.2.0"}},
		{Name: "inline", Description: "d", Body: "b"},
	}
	if err := validateExtras(ok, nil, "mcp_servers"); err != nil {
		t.Fatal(err)
	}
	if ok[0].Source.Timeout.D() != 5*time.Minute || ok[1].Source.Ref != "main" || ok[1].Source.Path != "skills" {
		t.Fatalf("defaults not filled: %+v %+v", ok[0].Source, ok[1].Source)
	}
	long := strings.Repeat("x", 4<<10+1)
	for _, c := range []struct {
		sk   protocol.Skill
		want string
	}{
		{protocol.Skill{Name: "a", Source: &config.SkillSource{Type: "zip"}}, "invalid"},
		{protocol.Skill{Name: "a", Source: &config.SkillSource{}}, "type is required"},
		{protocol.Skill{Name: "a", Source: &config.SkillSource{Type: "command"}}, "run is required"},
		{protocol.Skill{Name: "a", Source: &config.SkillSource{Type: "command", Run: long}}, "run is required"},
		{protocol.Skill{Name: "a", Body: "b", Source: &config.SkillSource{Type: "command", Run: "x"}}, "exclusive"},
		{protocol.Skill{Name: "a", Source: &config.SkillSource{Type: "command", Run: "x", Timeout: config.Duration(5 * time.Second)}}, "between 10s and 30m"},
		{protocol.Skill{Name: "a", Source: &config.SkillSource{Type: "command", Run: "x", Timeout: config.Duration(31 * time.Minute)}}, "between 10s and 30m"},
		{protocol.Skill{Name: "a", Source: &config.SkillSource{Type: "git"}}, "url is required"},
		{protocol.Skill{Name: "a", Source: &config.SkillSource{Type: "git", URL: "file:///tmp/x"}}, "must be https://"},
		{protocol.Skill{Name: "a", Source: &config.SkillSource{Type: "git", URL: "https://u:p@h/o/r"}}, "must be https://"},
		{protocol.Skill{Name: "a", Source: &config.SkillSource{Type: "git", URL: "https://h/o/r", Path: "a/../../b"}}, "without .."},
		{protocol.Skill{Name: "a", Source: &config.SkillSource{Type: "git", URL: "https://h/o/r", Path: "/etc"}}, "without .."},
		{protocol.Skill{Name: "a", Source: &config.SkillSource{Type: "git", URL: "https://h/o/r", Ref: "--upload-pack=x"}}, "branch or tag"},
		{protocol.Skill{Name: "a", Body: "b"}, "description is required"},
	} {
		if err := validateExtras([]protocol.Skill{c.sk}, nil, "mcp_servers"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%+v: err=%v, want %q", c.sk.Source, err, c.want)
		}
	}
}
