package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
	"github.com/joaovescudero/drover/internal/worker"
)

const secretValue = "supersecretvalue"

// errEnv is a control plane with three projects: drover (error
// report destination, GitHub issues on a fake API), acme and beta. Worker
// "fake" is driven by hand over HTTP; worker "wk" can be started for real.
type errEnv struct {
	t     *testing.T
	root  string
	s     *Server
	ts    *httptest.Server
	admin *client.Client
	fake  *client.Client
	ctx   context.Context

	mu     sync.Mutex
	issues []map[string]any // created on the fake GitHub
}

func newErrEnv(t *testing.T, rc *ErrorReportsConfig) *errEnv {
	t.Helper()
	e := &errEnv{t: t, root: t.TempDir()}
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "POST" && r.URL.Path == "/repos/o/r/issues":
			var in map[string]any
			json.NewDecoder(r.Body).Decode(&in)
			e.issues = append(e.issues, in)
			n := 100 + len(e.issues)
			json.NewEncoder(w).Encode(map[string]any{"number": n, "title": in["title"], "body": in["body"],
				"html_url": fmt.Sprintf("https://gh/o/r/issues/%d", n), "state": "open"})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/o/r/issues/") && !strings.Contains(r.URL.Path, "/comments"):
			num := strings.TrimPrefix(r.URL.Path, "/repos/o/r/issues/")
			json.NewEncoder(w).Encode(map[string]any{"number": num, "title": "issue", "body": "body",
				"html_url": "https://gh/o/r/issues/" + num, "state": "open"})
		case r.URL.Path == "/user":
			w.Write([]byte(`{"login":"me"}`))
		case strings.Contains(r.URL.Path, "/comments"):
			w.Write([]byte(`[]`))
		default:
			w.Write([]byte(`{"items":[]}`))
		}
	}))
	t.Cleanup(gh.Close)
	projects := filepath.Join(e.root, "projects")
	writeFile(t, filepath.Join(projects, "drover", "project.yaml"), `
id: drover
tracker:
  type: github_issues
  owner: o
  repo: r
  api_url: `+gh.URL+`
  token: secret:T
  create: {labels: [ai-agent]}
ingest: {enabled: true, start_run: false, review_spec: false}
intake: {enabled: false, auto_start: false}
repos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]
`)
	writeFile(t, filepath.Join(projects, "drover", "workflow.yaml"), `
steps:
  - id: go_ahead
    type: approval
    when: '{{eq .Task.Origin "ingest"}}'
    with: {message: "Spec ready"}
  - {id: implement, type: set, with: {vars: {implemented: "yes"}}}
`)
	for _, p := range []string{"acme", "beta", "plain"} {
		tr := "tracker: {type: github_issues, owner: o, repo: r, api_url: " + gh.URL + ", token: secret:T}\ningest: {enabled: true, review_spec: false}"
		if p == "plain" {
			tr = "tracker: {type: none}"
		}
		writeFile(t, filepath.Join(projects, p, "project.yaml"), `
id: `+p+`
`+tr+`
repos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]
`)
		writeFile(t, filepath.Join(projects, p, "workflow.yaml"), `
steps:
  - {id: hello, type: log, with: {message: "hi {{.Task.Key}}"}}
  - {id: boom, type: log, with: {message: '{{index .Vars "nope" "`+secretValue+`"}}'}}
`)
	}
	adminTok, wkTok, fakeTok := strings.Repeat("a", 20), strings.Repeat("w", 20), strings.Repeat("f", 20)
	t.Setenv("T_ERR_ADMIN", adminTok)
	t.Setenv("T_ERR_WK", wkTok)
	t.Setenv("T_ERR_FAKE", fakeTok)
	writeFile(t, filepath.Join(e.root, "wk", "secrets", "drover.env"), "T=ghtoken\n")
	writeFile(t, filepath.Join(e.root, "wk", "secrets", "acme.env"), "T=ghtoken\nX="+secretValue+"\n")
	cfg := &Config{DataDir: filepath.Join(e.root, "data"), ProjectsDir: projects, AdminToken: "osenv:T_ERR_ADMIN",
		Workers: map[string]string{"wk": "osenv:T_ERR_WK", "fake": "osenv:T_ERR_FAKE"}, ErrorReports: rc}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	s.syncReports = true
	e.s = s
	e.ts = httptest.NewServer(s.routes())
	t.Cleanup(e.ts.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	e.ctx = ctx
	e.admin = client.New(e.ts.URL, adminTok)
	e.fake = client.New(e.ts.URL, fakeTok)
	return e
}

func newTestServer(t *testing.T, rc *ErrorReportsConfig) *Server { return newErrEnv(t, rc).s }

func enabledReports(max int) *ErrorReportsConfig {
	return &ErrorReportsConfig{Enabled: true, Project: "drover", MaxPerDay: max}
}

// failRun creates a run with a task snapshot, leases it to "fake" and
// reports it terminal with the given update.
func (e *errEnv) failRun(project, key, origin string, u protocol.RunUpdate) string {
	e.t.Helper()
	tj, _ := json.Marshal(model.Task{Key: key, Title: "Confidential title", Description: "Confidential description", Origin: origin})
	run, err := e.s.store.CreateRun(project, key, "Confidential title", "", "app", protocol.StatusQueued, tj)
	if err != nil || run == nil {
		e.t.Fatalf("create run: %v", err)
	}
	leased, err := e.s.store.Lease("fake", "", []string{project}, time.Minute, time.Minute, nil)
	if err != nil || leased == nil || leased.ID != run.ID {
		e.t.Fatalf("lease: %v %+v", err, leased)
	}
	e.s.store.AddEvents(run.ID, []protocol.Event{{Kind: "warn", Step: "hello", Message: "slow tracker at attempt 3"}, {Kind: "info", Message: "noise"}})
	if u.Status == "" {
		u.Status = protocol.StatusFailed
	}
	if _, err := e.fake.Do(e.ctx, "POST", "/api/worker/runs/"+run.ID+"/update", u, nil); err != nil {
		e.t.Fatal(err)
	}
	return run.ID
}

func (e *errEnv) reports() []*protocol.Ingest {
	e.t.Helper()
	list, err := e.s.store.ListIngests("", 100)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []*protocol.Ingest
	for _, in := range list {
		if in.Source == protocol.SourceErrorReport {
			out = append(out, in)
		}
	}
	return out
}

func (e *errEnv) events(runID string) string {
	evs, _ := e.s.store.Events(runID, 0, 1000)
	var all []string
	for _, ev := range evs {
		all = append(all, "["+ev.Step+"] "+ev.Kind+": "+ev.Message)
	}
	return strings.Join(all, "\n")
}

func internalFailure(msg, step, stepType string) protocol.RunUpdate {
	return protocol.RunUpdate{Message: msg, FailureKind: protocol.FailureInternal, ErrorStep: step, ErrorStepType: stepType}
}

func TestErrorReportsRunFailures(t *testing.T) {
	e := newErrEnv(t, enabledReports(10))

	// Unexpected failure -> one error_report ingest in the destination project.
	r1 := e.failRun("acme", "ACME-1", "", internalFailure("step implement: agent output is not valid JSON at offset 12", "implement", "agent"))
	reps := e.reports()
	if len(reps) != 1 {
		for _, r := range reps {
			t.Log(r.Title)
		}
		t.Fatalf("reports = %d", len(reps))
	}
	in := reps[0]
	if in.Project != "drover" || in.Status != "pending" || fmt.Sprint(in.Labels) != "[bug]" {
		t.Fatalf("ingest = %+v", in)
	}
	if !strings.HasPrefix(in.Title, "Error: agent — agent output is not valid JSON") {
		t.Errorf("title = %q", in.Title)
	}
	for _, want := range []string{"**Project:** acme", "**Run:** " + r1, "implement (`agent`)", "agent output is not valid JSON at offset 12",
		"[hello] warn: slow tracker at attempt 3", "**Worker:** fake"} {
		if !strings.Contains(in.Briefing, want) {
			t.Errorf("briefing missing %q:\n%s", want, in.Briefing)
		}
	}
	for _, leak := range []string{"Confidential", "noise"} {
		if strings.Contains(in.Briefing, leak) {
			t.Errorf("briefing leaks %q:\n%s", leak, in.Briefing)
		}
	}
	if ev := e.events(r1); !strings.Contains(ev, "error reported to drover: ingest "+in.ID) {
		t.Errorf("run events:\n%s", ev)
	}

	// Same bug, other IDs/numbers, other project -> deduplicated.
	r2 := e.failRun("beta", "B-2", "", internalFailure("step code: agent output is not valid JSON at offset 999", "code", "agent"))
	if n := len(e.reports()); n != 1 {
		t.Fatalf("dedup failed: %d reports", n)
	}
	rep, err := e.s.store.ErrorReportByIngest(in.ID)
	if err != nil || rep.Count != 2 || fmt.Sprint(rep.Projects) != "[acme beta]" || rep.LastRunID != r2 {
		t.Fatalf("report = %+v err=%v", rep, err)
	}
	if ev := e.events(r2); !strings.Contains(ev, "error already reported: ingest "+in.ID) {
		t.Errorf("run events:\n%s", ev)
	}

	// Expected failures, cancellations and older workers are not reported.
	e.failRun("acme", "ACME-3", "", protocol.RunUpdate{Message: "step ci: CI failed: build", FailureKind: protocol.FailureTask, ErrorStep: "ci", ErrorStepType: "ci.wait"})
	e.failRun("acme", "ACME-4", "", protocol.RunUpdate{Message: "step x: boom"}) // no failure_kind
	e.failRun("acme", "ACME-5", "", protocol.RunUpdate{Status: protocol.StatusCancelled, Message: "cancelled"})
	if n := len(e.reports()); n != 1 {
		t.Fatalf("expected failures reported: %d reports", n)
	}

	// The report becomes a task: run queued (start_run/auto_start are off),
	// Origin=error_report; the dashboard sees count and projects.
	var hb protocol.HeartbeatResponse
	if _, err := e.fake.Do(e.ctx, "POST", "/api/worker/heartbeat", protocol.HeartbeatRequest{Hostname: "h", Version: "v1.2.3"}, &hb); err != nil || !hb.Ingest {
		t.Fatalf("heartbeat: %v %+v", err, hb)
	}
	var claimed []protocol.Ingest
	e.fake.Do(e.ctx, "GET", "/api/worker/ingest", nil, &claimed)
	if len(claimed) != 1 || claimed[0].Source != protocol.SourceErrorReport {
		t.Fatalf("claimed = %+v", claimed)
	}
	if _, err := e.fake.Do(e.ctx, "POST", "/api/worker/ingest/"+in.ID+"/result", protocol.IngestResult{Task: &model.Task{Key: "77", Title: in.Title, URL: "https://gh/o/r/issues/77"}}, nil); err != nil {
		t.Fatal(err)
	}
	got, _ := e.s.store.GetIngest(in.ID)
	run, err := e.s.store.GetRun(got.RunID)
	if err != nil || run.Status != protocol.StatusQueued || run.Project != "drover" {
		t.Fatalf("report run = %+v err=%v", run, err)
	}
	tj, _ := e.s.store.TaskJSON(run.ID)
	if !strings.Contains(string(tj), `"origin":"error_report"`) {
		t.Errorf("task = %s", tj)
	}
	var list []protocol.Ingest
	e.admin.Do(e.ctx, "GET", "/api/ingest?project=drover", nil, &list)
	if len(list) != 1 || list[0].ReportCount != 2 || fmt.Sprint(list[0].ReportProjects) != "[acme beta]" {
		t.Errorf("dashboard list = %+v", list)
	}
	// Later duplicates link to the issue.
	r3 := e.failRun("acme", "ACME-6", "", internalFailure("step implement: agent output is not valid JSON at offset 1", "implement", "agent"))
	if ev := e.events(r3); !strings.Contains(ev, "error already reported: https://gh/o/r/issues/77") {
		t.Errorf("run events:\n%s", ev)
	}

	// Anti-loop: the report's own run failing internally only counts.
	leased, _ := e.s.store.Lease("fake", "", []string{"drover"}, time.Minute, time.Minute, nil)
	if leased == nil || leased.ID != run.ID {
		t.Fatalf("lease report run: %+v", leased)
	}
	e.fake.Do(e.ctx, "POST", "/api/worker/runs/"+run.ID+"/update", protocol.RunUpdate{Status: protocol.StatusFailed,
		Message: "step implement: something completely different", FailureKind: protocol.FailureInternal, ErrorStepType: "agent",
		State: json.RawMessage(`{"task":{"key":"77","origin":"error_report"}}`)}, nil)
	if n := len(e.reports()); n != 1 {
		t.Fatalf("anti-loop failed: %d reports", n)
	}
	rep, _ = e.s.store.ErrorReportByIngest(in.ID)
	if rep.Count != 4 {
		t.Errorf("count = %d", rep.Count)
	}
	if ev := e.events(run.ID); !strings.Contains(ev, "error already reported: https://gh/o/r/issues/77") {
		t.Errorf("report run events:\n%s", ev)
	}
}

func TestErrorReportsLimitIngestAndProcess(t *testing.T) {
	e := newErrEnv(t, enabledReports(3))
	// Ingest failure of a normal briefing -> reported (kind ingest).
	var hb protocol.HeartbeatResponse
	e.fake.Do(e.ctx, "POST", "/api/worker/heartbeat", protocol.HeartbeatRequest{Hostname: "h"}, &hb)
	var normal protocol.Ingest
	if _, err := e.admin.Do(e.ctx, "POST", "/api/ingest", protocol.CreateIngestRequest{Project: "acme", Briefing: "Confidential briefing"}, &normal); err != nil {
		t.Fatal(err)
	}
	if normal.Source != protocol.SourceInbox {
		t.Fatalf("source = %q", normal.Source)
	}
	var claimed []protocol.Ingest
	e.fake.Do(e.ctx, "GET", "/api/worker/ingest", nil, &claimed)
	e.fake.Do(e.ctx, "POST", "/api/worker/ingest/"+normal.ID+"/result", protocol.IngestResult{Error: "POST https://jira/rest/api/3/issue: 500 boom"}, nil)
	reps := e.reports()
	if len(reps) != 1 || !strings.Contains(reps[0].Briefing, "**Ingest:** "+normal.ID) || strings.Contains(reps[0].Briefing, "Confidential") {
		t.Fatalf("ingest report = %+v", reps)
	}

	// A failing error_report ingest is never reported (anti-loop).
	e.fake.Do(e.ctx, "GET", "/api/worker/ingest", nil, &claimed)
	if len(claimed) != 1 || claimed[0].Source != protocol.SourceErrorReport {
		t.Fatalf("claimed = %+v", claimed)
	}
	e.fake.Do(e.ctx, "POST", "/api/worker/ingest/"+claimed[0].ID+"/result", protocol.IngestResult{Error: "github down"}, nil)
	if n := len(e.reports()); n != 1 {
		t.Fatalf("anti-loop: %d reports", n)
	}

	// Worker process errors -> reported; failures sending reports are not.
	pes := []protocol.ProcessError{
		{Kind: "process", Project: "acme", Op: "bundle", Message: "invalid bundle: project.yaml: line 3", Count: 1},
		{Kind: "process", Op: "error_reports", Message: "could not send"},
	}
	if _, err := e.fake.Do(e.ctx, "POST", "/api/worker/errors", pes, nil); err != nil {
		t.Fatal(err)
	}
	reps = e.reports()
	if len(reps) != 2 || !strings.HasPrefix(reps[0].Title, "Error: bundle — invalid bundle") || !strings.Contains(reps[0].Briefing, "**Project:** acme") {
		t.Fatalf("process reports = %+v", reps)
	}

	// Project config invalid on reload -> reported once (kind process), only
	// after it persisted for config_grace.
	writeFile(t, filepath.Join(e.root, "projects", "broken", "project.yaml"), "id: broken\nnot valid: [\n")
	e.s.cfg.ErrorReports.ConfigGrace = config.Duration(20 * time.Millisecond)
	if got := e.s.reloadProjects(); len(got) != 0 {
		t.Fatalf("config error reported before grace: %+v", got)
	}
	time.Sleep(30 * time.Millisecond)
	for _, r := range e.s.reloadProjects() {
		e.s.report(r)
	}
	reps = e.reports()
	if len(reps) != 3 || !strings.Contains(reps[0].Title, "project_config") || !strings.Contains(reps[0].Briefing, "**Project:** broken") {
		t.Fatalf("config report = %+v", reps)
	}
	if got := e.s.reloadProjects(); len(got) != 0 {
		t.Errorf("unchanged error reported again: %+v", got)
	}

	// Daily limit (3) reached: a new fingerprint is not reported nor recorded.
	r := e.failRun("acme", "ACME-9", "", internalFailure("step x: claude exited: signal killed", "x", "agent"))
	if n := len(e.reports()); n != 3 {
		t.Fatalf("limit not enforced: %d reports", n)
	}
	if ev := e.events(r); !strings.Contains(ev, "daily limit (3) reached") {
		t.Errorf("run events:\n%s", ev)
	}
	norm := normalizeError("step x: claude exited: signal killed", "acme")
	if _, err := e.s.store.GetErrorReport(fingerprint(reportRun, "agent", norm)); err != store.ErrNotFound {
		t.Errorf("limited error recorded: %v", err)
	}
	// ...but a known fingerprint still deduplicates.
	e.s.report(errorReport{Kind: reportProcess, Project: "broken", Op: "project_config", Message: "project config invalid: " + e.s.projects["broken"].err.Error()})
	if rep, _ := e.s.store.ErrorReportByIngest(reps[0].ID); rep == nil || rep.Count != 2 {
		t.Errorf("config report not deduplicated: %+v", rep)
	}
}

func TestErrorReportsDisabled(t *testing.T) {
	for name, rc := range map[string]*ErrorReportsConfig{
		"absent":       nil,
		"disabled":     {Enabled: false, Project: "drover"},
		"no project":   {Enabled: true, Project: "nope"},
		"no ingest":    {Enabled: true, Project: "plain"},
		"empty target": {Enabled: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newErrEnv(t, rc)
			if e.s.reports != nil {
				t.Fatal("reports enabled")
			}
			e.failRun("acme", "A-1", "", internalFailure("step x: panic: boom", "x", "agent"))
			e.fake.Do(e.ctx, "POST", "/api/worker/errors", []protocol.ProcessError{{Op: "heartbeat", Message: "down", Count: 5}}, nil)
			if n := len(e.reports()); n != 0 {
				t.Fatalf("%d reports while disabled", n)
			}
		})
	}
}

func TestErrorReportsConfigYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "server.yaml")
	os.WriteFile(path, []byte("admin_token: x\nerror_reports:\n  enabled: true\n  project: drover\n  labels: [bug, auto]\n  max_per_day: 2\n  dedup_window: 48h\n"), 0o600)
	c, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	r := c.ErrorReports
	if r == nil || !r.Enabled || r.Project != "drover" || fmt.Sprint(r.Labels) != "[bug auto]" || r.MaxPerDay != 2 || r.DedupWindow != config.Duration(48*time.Hour) {
		t.Fatalf("config = %+v", r)
	}
	d := &ErrorReportsConfig{}
	d.applyDefaults()
	if fmt.Sprint(d.Labels) != "[bug]" || d.MaxPerDay != 5 || d.DedupWindow.D() != 168*time.Hour {
		t.Fatalf("defaults = %+v", d)
	}
}

// TestErrorReportE2EWorker: a real worker fails a run unexpectedly (template
// error carrying a project secret); the report becomes a GitHub issue with
// the project labels plus `bug`, without the secret or the task content, and
// its run skips the Inbox approval gate and finishes.
func TestErrorReportE2EWorker(t *testing.T) {
	e := newErrEnv(t, enabledReports(5))
	w, err := worker.New(&worker.Config{Server: e.ts.URL, Token: "osenv:T_ERR_WK", Name: "wk", DataDir: filepath.Join(e.root, "wk"), Capacity: 2,
		HeartbeatInterval: 300 * time.Millisecond}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	go w.Run(e.ctx)

	tj, _ := json.Marshal(model.Task{Key: "ACME-1", Title: "Confidential title", Description: "Confidential description"})
	failed, _ := e.s.store.CreateRun("acme", "ACME-1", "Confidential title", "", "app", protocol.StatusQueued, tj)
	deadline := time.Now().Add(30 * time.Second)
	var in *protocol.Ingest
	for in == nil || in.RunID == "" {
		if time.Now().After(deadline) {
			r, _ := e.s.store.GetRun(failed.ID)
			t.Fatalf("no report run; failed run = %+v ingest = %+v\n%s", r, in, e.events(failed.ID))
		}
		if reps := e.reports(); len(reps) == 1 {
			in = reps[0]
		}
		time.Sleep(100 * time.Millisecond)
	}
	r, _ := e.s.store.GetRun(failed.ID)
	if r.Status != protocol.StatusFailed || r.FailureKind != protocol.FailureInternal || strings.Contains(r.Message, secretValue) {
		t.Fatalf("failed run = %+v", r)
	}
	e.mu.Lock()
	if len(e.issues) != 1 {
		t.Fatalf("issues = %v", e.issues)
	}
	issue := e.issues[0]
	e.mu.Unlock()
	body := fmt.Sprint(issue["body"])
	if fmt.Sprint(issue["labels"]) != "[ai-agent bug]" || !strings.Contains(body, "**Project:** acme") || !strings.Contains(body, "boom (`log`)") {
		t.Errorf("issue = %v", issue)
	}
	if !strings.Contains(body, "***") || strings.Contains(body, secretValue) || strings.Contains(body, "Confidential") ||
		strings.Contains(body, strings.Repeat("w", 20)) || strings.Contains(fmt.Sprint(issue["title"]), secretValue) {
		t.Errorf("issue leaks secrets or task content:\n%s", body)
	}
	var d struct {
		Run protocol.Run `json:"run"`
	}
	for !protocol.Terminal(d.Run.Status) && time.Now().Before(deadline) {
		e.admin.Do(e.ctx, "GET", "/api/runs/"+in.RunID, nil, &d)
		time.Sleep(100 * time.Millisecond)
	}
	if d.Run.Status != protocol.StatusSucceeded || !strings.Contains(string(d.Run.State), `"origin":"error_report"`) ||
		!strings.Contains(string(d.Run.State), `"implemented":"yes"`) {
		t.Fatalf("report run = %+v\n%s", d.Run, e.events(in.RunID))
	}
	if ev := e.events(in.RunID); !strings.Contains(ev, "[go_ahead] step: skipped") {
		t.Errorf("go_ahead not skipped:\n%s", ev)
	}
	time.Sleep(1200 * time.Millisecond) // reporter flush
	if ev := e.events(failed.ID); !strings.Contains(ev, "error reported to drover: ingest "+in.ID) || strings.Contains(ev, secretValue) {
		t.Errorf("failed run events:\n%s", ev)
	}
}

// TestInboxIngestKeepsOrigin: normal Inbox items still create Origin=ingest runs.
func TestInboxIngestKeepsOrigin(t *testing.T) {
	e := newErrEnv(t, enabledReports(5))
	var hb protocol.HeartbeatResponse
	e.fake.Do(e.ctx, "POST", "/api/worker/heartbeat", protocol.HeartbeatRequest{Hostname: "h"}, &hb)
	var in protocol.Ingest
	e.admin.Do(e.ctx, "POST", "/api/ingest", protocol.CreateIngestRequest{Project: "drover", Briefing: "do it"}, &in)
	var claimed []protocol.Ingest
	e.fake.Do(e.ctx, "GET", "/api/worker/ingest", nil, &claimed)
	// start_run is false: no run for Inbox items, unlike error reports.
	e.fake.Do(e.ctx, "POST", "/api/worker/ingest/"+in.ID+"/result", protocol.IngestResult{Task: &model.Task{Key: "9"}}, nil)
	got, _ := e.s.store.GetIngest(in.ID)
	if got.Status != "done" || got.RunID != "" {
		t.Fatalf("ingest = %+v", got)
	}
	// with start_run the run is an Inbox run (stops at the go_ahead gate)
	e.s.mu.Lock()
	b := e.s.projects["drover"].bundle
	b.Project.Ingest.StartRun = true
	e.s.mu.Unlock()
	e.admin.Do(e.ctx, "POST", "/api/ingest", protocol.CreateIngestRequest{Project: "drover", Briefing: "do more"}, &in)
	e.fake.Do(e.ctx, "GET", "/api/worker/ingest", nil, &claimed)
	e.fake.Do(e.ctx, "POST", "/api/worker/ingest/"+in.ID+"/result", protocol.IngestResult{Task: &model.Task{Key: "10"}}, nil)
	got, _ = e.s.store.GetIngest(in.ID)
	run, err := e.s.store.GetRun(got.RunID)
	if err != nil || run.Status != protocol.StatusPending {
		t.Fatalf("run = %+v err=%v", run, err)
	}
	tj, _ := e.s.store.TaskJSON(run.ID)
	if !strings.Contains(string(tj), `"origin":"ingest"`) {
		t.Errorf("task = %s", tj)
	}
}
