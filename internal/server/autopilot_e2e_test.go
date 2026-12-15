package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/vcs"
	"github.com/joaovescudero/drover/internal/worker"
)

// TestMain doubles as the "application" started by the autopilot e2e test:
// with AUTOPILOT_TEST_APP set, the test binary is a tiny HTTP server.
func TestMain(m *testing.M) {
	if addr := os.Getenv("AUTOPILOT_TEST_APP"); addr != "" {
		http.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
		http.ListenAndServe(addr, nil)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// localVCS clones from a local bare repository.
type localVCS struct {
	vcs.Provider
	url string
}

func (l localVCS) CloneURL() string                    { return l.url }
func (l localVCS) GitCredentials() (user, pass string) { return "", "" }

func gitInit(t *testing.T, dir string) string {
	t.Helper()
	src, bare := filepath.Join(dir, "src"), filepath.Join(dir, "remote.git")
	for _, args := range [][]string{
		{"init", "-q", "-b", "main", src},
		{"-C", src, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "init"},
		{"clone", "-q", "--bare", src, bare},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return bare
}

// fakeClaude writes a `claude` stand-in that records the prompt and prints
// stream-json with a rate_limit_event (format of the real CLI) and a result.
func fakeClaude(t *testing.T, dir string) string {
	t.Helper()
	bin := filepath.Join(dir, "claude")
	script := `#!/bin/sh
n=$(cat "$FAKE_DIR/count" 2>/dev/null || echo 0); n=$((n+1)); echo $n > "$FAKE_DIR/count"
cat > "$FAKE_DIR/prompt-$n.txt"
echo '{"type":"system","subtype":"init","session_id":"s'$n'"}'
cat "$FAKE_DIR/rate.jsonl"
cat "$FAKE_DIR/result.jsonl"
`
	writeFile(t, bin, script)
	os.Chmod(bin, 0o700)
	return bin
}

func setRate(t *testing.T, dir string, util float64) {
	t.Helper()
	reset := time.Now().Add(3 * time.Hour).Unix()
	writeFile(t, filepath.Join(dir, "rate.jsonl"), fmt.Sprintf(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":%d,"rateLimitType":"five_hour","unifiedWindows":{"five_hour":{"utilization":%g,"resetsAt":%d,"status":"allowed"},"seven_day":{"utilization":0.1,"resetsAt":%d,"status":"allowed"}}}}`+"\n", reset, util, reset, reset+86400))
}

func setFindings(t *testing.T, dir string, findings []protocol.AutopilotFinding) {
	t.Helper()
	out, _ := json.Marshal(map[string]any{"findings": findings, "summary": "repo is ok-ish"})
	line, _ := json.Marshal(map[string]any{"type": "result", "subtype": "success", "session_id": "s", "result": "```json\n" + string(out) + "\n```",
		"total_cost_usd": 0.25, "num_turns": 3})
	writeFile(t, filepath.Join(dir, "result.jsonl"), string(line)+"\n")
}

func readPrompts(dir string) string {
	files, _ := filepath.Glob(filepath.Join(dir, "prompt-*.txt"))
	var b strings.Builder
	for _, f := range files {
		data, _ := os.ReadFile(f)
		if strings.Contains(string(data), "autopilot of project") {
			b.WriteString(string(data) + "\n=====\n")
		}
	}
	return b.String()
}

// TestAutopilotE2E: control plane + worker + fake agent/tracker/repo.
// cycle → 2 internal (IN-) tasks whose runs follow auto_start → next cycle
// only after they finish → repeated findings create nothing → idle → run now
// blocked by quota (85% ≥ 80%) → override raises the limit without restart →
// pause blocks; the app is started, probed by e2e and killed.
func TestAutopilotE2E(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected tracker write: %s %s", r.Method, r.URL.Path)
		}
		w.Write([]byte(`{"items":[]}`))
	}))
	defer gh.Close()
	root := t.TempDir()
	fake := filepath.Join(root, "fake")
	os.MkdirAll(fake, 0o700)
	claude := fakeClaude(t, fake)
	setRate(t, fake, 0.34)
	findings := []protocol.AutopilotFinding{
		{Title: "Fix lint error in x", Briefing: "## Problem\nlint fails: unused variable x", Category: "bugs", Priority: "high", Fingerprint: "lint-unused-x"},
		{Title: "Add tests for healthz", Briefing: "## Problem\n/healthz has no test", Category: "tests", Priority: "medium", Fingerprint: "healthz-tests"},
	}
	setFindings(t, fake, findings)
	bare := gitInit(t, root)
	self, _ := os.Executable()
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	appAddr := l.Addr().String()
	l.Close()

	proj := filepath.Join(root, "projects", "auto")
	writeFile(t, filepath.Join(proj, "project.yaml"), `
id: auto
tracker: {type: github_issues, owner: o, repo: r, api_url: `+gh.URL+`, token: secret:T, create: {labels: [ai-agent]}}
external_writes: {task_create: false}
intake: {enabled: false, auto_start: true}
env: {AUTOPILOT_TEST_APP: "`+appAddr+`", APP_BIN: "`+self+`"}
ai: {provider: claude-code, binary: "`+claude+`", env: {FAKE_DIR: "`+fake+`"}}
repos:
  - name: app
    type: github
    owner: o
    repo: r
    token: secret:T
    setup: ["echo setup done"]
    commands: {test: "echo all tests passed", lint: "echo 'lint: unused variable x' && exit 1"}
autopilot:
  enabled: true
  idle_interval: 1h
  app:
    start: 'exec "$APP_BIN"'
    ready: "http://`+appAddr+`/healthz"
    url: "http://`+appAddr+`"
    e2e: ['echo "e2e against $APP_URL ok"']
`)
	writeFile(t, filepath.Join(proj, "workflow.yaml"), `
steps:
  - {id: hello, type: log, with: {message: "working on {{.Task.Key}}"}}
`)
	adminTok, wTok := strings.Repeat("p", 20), strings.Repeat("q", 20)
	t.Setenv("T_ADMIN_AP", adminTok)
	t.Setenv("T_WK_AP", wTok)
	writeFile(t, filepath.Join(root, "wk", "secrets", "auto.env"), "T=tok\n")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := New(&Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_ADMIN_AP", Workers: map[string]string{"wk": "osenv:T_WK_AP"}}, log)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w, err := worker.New(&worker.Config{Server: ts.URL, Token: "osenv:T_WK_AP", Name: "wk", DataDir: filepath.Join(root, "wk"),
		Capacity: 4, HeartbeatInterval: 200 * time.Millisecond}, log)
	if err != nil {
		t.Fatal(err)
	}
	w.NewVCS = func(config.RepoConfig, *secrets.Resolver) (vcs.Provider, error) { return localVCS{url: bare}, nil }
	go w.Run(ctx)

	admin := client.New(ts.URL, adminTok)
	status := func() protocol.AutopilotStatus {
		var list []protocol.AutopilotStatus
		if _, err := admin.Do(ctx, "GET", "/api/autopilot?project=auto", nil, &list); err != nil || len(list) != 1 {
			t.Fatalf("status: %v %v", list, err)
		}
		return list[0]
	}
	waitFor := func(what string, cond func(st protocol.AutopilotStatus) bool) protocol.AutopilotStatus {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			if st := status(); cond(st) {
				return st
			}
			time.Sleep(100 * time.Millisecond)
		}
		st := status()
		b, _ := json.MarshalIndent(st, "", " ")
		t.Fatalf("timeout waiting for %s:\n%s", what, b)
		return st
	}
	cycles := func(st protocol.AutopilotStatus, status string) []*protocol.AutopilotCycle {
		var out []*protocol.AutopilotCycle
		for _, c := range st.Cycles {
			if c.Status == status {
				out = append(out, c)
			}
		}
		return out
	}

	// ---- cycle 1: first reading comes from a usage probe, then 2 tasks
	st := waitFor("cycle 1 tasks finished", func(st protocol.AutopilotStatus) bool {
		done := cycles(st, protocol.CycleDone)
		if len(done) != 1 || len(done[0].Tasks) != 2 {
			return false
		}
		for _, tk := range done[0].Tasks {
			if tk.RunStatus != protocol.StatusSucceeded {
				return false
			}
		}
		return true
	})
	if len(cycles(st, protocol.CycleSkipped)) == 0 || cycles(st, protocol.CycleSkipped)[0].Reason != protocol.ReasonQuotaUnknown {
		t.Errorf("expected a skipped quota_unknown check before the first reading: %+v", st.Cycles)
	}
	if st.QuotaSource != "subscription" || st.UsagePct < 33 || st.UsagePct > 35 || st.Usage == nil || st.Usage.ResetsAt.IsZero() {
		t.Errorf("usage = %+v pct=%v src=%s", st.Usage, st.UsagePct, st.QuotaSource)
	}
	c1 := cycles(st, protocol.CycleDone)[0]
	if c1.CostUSD != 0.25 || !strings.Contains(c1.Summary, "2 tarefa(s) criada(s)") {
		t.Errorf("cycle 1 = %+v", c1)
	}
	var runs []protocol.Run
	admin.Do(ctx, "GET", "/api/runs?project=auto&source=autopilot", nil, &runs)
	if len(runs) != 2 {
		t.Fatalf("autopilot runs = %+v", runs)
	}
	lastRunUpdate := time.Time{}
	for _, r := range runs {
		if r.Source != "autopilot" || !strings.HasPrefix(r.TaskKey, "IN-") || r.Repo != "app" {
			t.Errorf("run = %+v", r)
		}
		if r.UpdatedAt.After(lastRunUpdate) {
			lastRunUpdate = r.UpdatedAt
		}
	}
	var ingests []protocol.Ingest
	admin.Do(ctx, "GET", "/api/ingest?project=auto", nil, &ingests)
	for _, in := range ingests {
		if in.Source != "autopilot" || strings.Join(in.Labels, ",") != "ai-agent,autopilot" || !strings.Contains(in.Briefing, "autopilot (ciclo "+c1.ID) {
			t.Errorf("ingest = %+v", in)
		}
	}
	prompt := readPrompts(fake)
	for _, want := range []string{"FAILED (exit 1)", "lint: unused variable x", "all tests passed", "The application is running at http://" + appAddr,
		"e2e against http://" + appAddr + " ok", "(nothing yet)"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q:\n%s", want, prompt)
		}
	}
	// the app process group was killed at the end of the cycle; the kill is
	// asynchronous, so give the port a few seconds to close
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		c, err := net.DialTimeout("tcp", appAddr, 300*time.Millisecond)
		if err != nil {
			break
		}
		c.Close()
		if time.Now().After(deadline) {
			t.Error("app still running after the cycle")
			break
		}
	}
	ws := filepath.Join(root, "wk", "projects", "auto", "workspaces", "autopilot-app")
	if out, err := exec.Command("git", "-C", ws, "config", "remote.origin.pushurl").Output(); err != nil || !strings.Contains(string(out), "push-disabled") {
		t.Errorf("push not disabled in %s: %s %v", ws, out, err)
	}

	// ---- cycle 2: only after cycle 1 runs finished; same findings -> duplicates
	setRate(t, fake, 0.85)
	st = waitFor("cycle 2 done", func(st protocol.AutopilotStatus) bool { return len(cycles(st, protocol.CycleDone)) == 2 })
	c2 := cycles(st, protocol.CycleDone)[0]
	if c2.StartedAt.Before(lastRunUpdate) {
		t.Errorf("cycle 2 started %s before cycle 1 runs finished %s", c2.StartedAt, lastRunUpdate)
	}
	if len(c2.Tasks) != 0 || len(c2.Findings) != 2 || c2.Findings[0].Outcome != "duplicate" {
		t.Errorf("cycle 2 = %+v findings=%+v", c2, c2.Findings)
	}
	if p := readPrompts(fake); !strings.Contains(p, "Fix lint error in x [lint-unused-x") {
		t.Errorf("dedupe list not in prompt:\n%s", p)
	}
	st = waitFor("idle after empty cycle", func(st protocol.AutopilotStatus) bool { return st.Reason == protocol.ReasonIdle })
	if st.NextAt == nil || time.Until(*st.NextAt) < 50*time.Minute {
		t.Errorf("next_at = %v", st.NextAt)
	}

	// ---- run now, but the quota reading (85%) is over the 80% limit
	if _, err := admin.Do(ctx, "POST", "/api/autopilot/auto/run", nil, nil); err != nil {
		t.Fatal(err)
	}
	st = waitFor("quota skip", func(st protocol.AutopilotStatus) bool {
		sk := cycles(st, protocol.CycleSkipped)
		return st.Reason == protocol.ReasonQuota && len(sk) > 0 && sk[0].Reason == protocol.ReasonQuota
	})
	if st.UsagePct < 84 || st.NextAt == nil {
		t.Errorf("quota status = pct %v next %v", st.UsagePct, st.NextAt)
	}

	// ---- override from the API raises the limit: no restart needed
	if _, err := admin.Do(ctx, "PUT", "/api/autopilot/auto/limits", map[string]any{"max_usage_pct": 150}, nil); err == nil {
		t.Error("invalid override accepted")
	}
	if _, err := admin.Do(ctx, "PUT", "/api/autopilot/auto/limits", map[string]any{"max_usage_pct": 90}, nil); err != nil {
		t.Fatal(err)
	}
	st = waitFor("cycle 3 after override", func(st protocol.AutopilotStatus) bool { return len(cycles(st, protocol.CycleDone)) == 3 })
	if st.Limits.MaxUsagePct != 90 || st.Sources["max_usage_pct"] != "override" || st.Sources["max_active_tasks"] != "yaml" {
		t.Errorf("limits = %+v sources=%v", st.Limits, st.Sources)
	}
	if _, err := admin.Do(ctx, "DELETE", "/api/autopilot/auto/limits", nil, nil); err != nil {
		t.Fatal(err)
	}
	if st = status(); st.Limits.MaxUsagePct != 80 || st.Sources["max_usage_pct"] != "yaml" {
		t.Errorf("reset limits = %+v %v", st.Limits, st.Sources)
	}

	// ---- pause blocks everything, including run now
	if _, err := admin.Do(ctx, "POST", "/api/autopilot/auto/pause", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Do(ctx, "POST", "/api/autopilot/auto/run", nil, nil); err == nil {
		t.Error("run now accepted while paused")
	}
	if st = status(); st.Reason != protocol.ReasonPaused || !st.Paused {
		t.Errorf("paused status = %+v", st)
	}
	n := len(st.Cycles)
	time.Sleep(time.Second)
	if st = status(); len(st.Cycles) != n {
		t.Errorf("cycles changed while paused: %d -> %d", n, len(st.Cycles))
	}
	admin.Do(ctx, "POST", "/api/autopilot/auto/resume", nil, nil)
	if st = status(); st.Paused {
		t.Error("resume did not clear pause")
	}
	var projects []protocol.ProjectInfo
	admin.Do(ctx, "GET", "/api/projects", nil, &projects)
	if len(projects) != 1 || !projects[0].Autopilot {
		t.Errorf("projects = %+v", projects)
	}
}
