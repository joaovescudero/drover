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
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/worker"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o700)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestServerWorkerE2E runs a real control plane and worker over HTTP:
// manual run -> lease -> events/state -> approval from the admin API ->
// completion, plus isolation: a worker not allowed by `hosts` never gets it.
func TestServerWorkerE2E(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "projects", "acme")
	writeFile(t, filepath.Join(proj, "project.yaml"), `
id: acme
hosts: [w1]
tracker: {type: none}
repos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]
`)
	writeFile(t, filepath.Join(proj, "workflow.yaml"), `
steps:
  - {id: hello, type: log, with: {message: "working on {{.Task.Key}}"}}
  - {id: gate, type: approval, with: {message: "go?"}}
  - {id: done, type: set, with: {vars: {feedback: "{{.Steps.gate.comment}}"}}}
`)
	adminTok, w1Tok, w2Tok := strings.Repeat("a", 20), strings.Repeat("b", 20), strings.Repeat("c", 20)
	t.Setenv("T_ADMIN", adminTok)
	t.Setenv("T_W1", w1Tok)
	t.Setenv("T_W2", w2Tok)
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_ADMIN", Workers: map[string]string{"w1": "osenv:T_W1", "w2": "osenv:T_W2"}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := New(cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startWorker := func(name, envVar string) {
		w, err := worker.New(&worker.Config{Server: ts.URL, Token: "osenv:" + envVar, Name: name,
			DataDir: filepath.Join(root, name), Capacity: 2}, log)
		if err != nil {
			t.Fatal(err)
		}
		go w.Run(ctx)
	}
	startWorker("w2", "T_W2") // not allowed to run acme
	startWorker("w1", "T_W1")

	admin := client.New(ts.URL, adminTok)
	var run protocol.Run
	if _, err := admin.Do(ctx, "POST", "/api/runs", protocol.CreateRunRequest{Project: "acme", TaskKey: "ACME-9", Start: true}, &run); err != nil {
		t.Fatal(err)
	}
	// duplicate active run is rejected
	if _, err := admin.Do(ctx, "POST", "/api/runs", protocol.CreateRunRequest{Project: "acme", TaskKey: "ACME-9"}, nil); err == nil {
		t.Fatal("expected conflict for duplicate active run")
	}

	type detail struct {
		Run         protocol.Run `json:"run"`
		ApprovalKey string       `json:"approval_key"`
	}
	waitFor := func(what string, cond func(d detail) bool) detail {
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			var d detail
			if _, err := admin.Do(ctx, "GET", "/api/runs/"+run.ID, nil, &d); err == nil && cond(d) {
				return d
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("timeout waiting for %s", what)
		return detail{}
	}
	d := waitFor("approval", func(d detail) bool { return d.ApprovalKey != "" })
	if d.Run.WorkerID != "w1" || d.ApprovalKey != "gate#1" || d.Run.Status != protocol.StatusRunning {
		t.Fatalf("unexpected run: %+v key=%s", d.Run, d.ApprovalKey)
	}
	if _, err := admin.Do(ctx, "POST", "/api/runs/"+run.ID+"/decision", protocol.Decision{Approved: true, Comment: "ship"}, nil); err != nil {
		t.Fatal(err)
	}
	d = waitFor("success", func(d detail) bool { return d.Run.Status == protocol.StatusSucceeded })
	if !strings.Contains(string(d.Run.State), `"feedback":"ship"`) {
		t.Fatalf("state missing feedback: %s", d.Run.State)
	}
	var evs []protocol.Event
	time.Sleep(1500 * time.Millisecond) // reporter flushes every second
	admin.Do(ctx, "GET", "/api/runs/"+run.ID+"/events", nil, &evs)
	var all []string
	for _, e := range evs {
		all = append(all, e.Message)
	}
	joined := strings.Join(all, "\n")
	for _, want := range []string{"leased by worker w1", "working on ACME-9", "gate#1 approved: ship"} {
		if !strings.Contains(joined, want) {
			t.Errorf("events missing %q:\n%s", want, joined)
		}
	}
	// w2 must never have been handed the project bundle.
	if _, err := os.Stat(filepath.Join(root, "w2", "projects", "acme")); err == nil {
		t.Error("worker w2 received project acme despite hosts restriction")
	}
	// worker auth cannot hit admin API
	if _, err := client.New(ts.URL, w1Tok).Do(ctx, "GET", "/api/runs", nil, nil); err == nil {
		t.Error("worker token accepted on admin API")
	}
}

// TestIngestE2E: briefing in the inbox -> worker creates a GitHub issue ->
// run starts -> refinement question answered via the admin API -> refined
// spec PATCHed onto the issue.
func TestIngestE2E(t *testing.T) {
	var mu sync.Mutex
	var created map[string]any
	var patched map[string]any
	var comments []string
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		issue := map[string]any{"number": 5, "title": "Add dark mode", "body": "", "html_url": "https://gh/o/r/issues/5", "state": "open"}
		if created != nil {
			issue["title"] = created["title"]
		}
		switch {
		case r.Method == "POST" && r.URL.Path == "/repos/o/r/issues":
			json.NewDecoder(r.Body).Decode(&created)
			issue["body"], issue["title"] = created["body"], created["title"]
			json.NewEncoder(w).Encode(issue)
		case r.Method == "GET" && r.URL.Path == "/repos/o/r/issues/5":
			if created != nil {
				issue["body"] = created["body"]
			}
			json.NewEncoder(w).Encode(issue)
		case r.Method == "PATCH" && r.URL.Path == "/repos/o/r/issues/5":
			json.NewDecoder(r.Body).Decode(&patched)
			json.NewEncoder(w).Encode(issue)
		case r.Method == "POST" && r.URL.Path == "/repos/o/r/issues/5/comments":
			var c map[string]string
			json.NewDecoder(r.Body).Decode(&c)
			comments = append(comments, c["body"])
			w.Write([]byte(`{}`))
		case strings.HasPrefix(r.URL.Path, "/repos/o/r/issues/5/comments"):
			w.Write([]byte(`[]`))
		case r.URL.Path == "/user":
			w.Write([]byte(`{"login":"me"}`))
		default:
			w.Write([]byte(`{"items":[]}`))
		}
	}))
	defer gh.Close()

	root := t.TempDir()
	proj := filepath.Join(root, "projects", "inbox")
	writeFile(t, filepath.Join(proj, "project.yaml"), `
id: inbox
tracker:
  type: github_issues
  owner: o
  repo: r
  api_url: `+gh.URL+`
  token: secret:T
  create: {labels: [ai-agent], assignee: "@me"}
ingest: {enabled: true, start_run: true, review_spec: false}
intake: {enabled: false, auto_start: true}
repos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]
`)
	writeFile(t, filepath.Join(proj, "workflow.yaml"), `
steps:
  - id: ask
    type: ask
    with: {questions: ["Which pages?"], post_to_tracker: true}
  - id: spec
    type: task.update
    with: {description: "## Goal\nDark mode on {{index .Steps.ask.answers 0}}", sync: description}
`)
	adminTok, wTok := strings.Repeat("a", 20), strings.Repeat("w", 20)
	t.Setenv("T_ADMIN2", adminTok)
	t.Setenv("T_WK", wTok)
	writeFile(t, filepath.Join(root, "wk", "secrets", "inbox.env"), "T=ghtoken\n")
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_ADMIN2", Workers: map[string]string{"wk": "osenv:T_WK"}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := New(cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w, err := worker.New(&worker.Config{Server: ts.URL, Token: "osenv:T_WK", Name: "wk", DataDir: filepath.Join(root, "wk"), Capacity: 2}, log)
	if err != nil {
		t.Fatal(err)
	}
	w.TitleAgent = titleAgent("Título: \"Adicionar tema escuro ao app\".")
	go w.Run(ctx)

	admin := client.New(ts.URL, adminTok)
	var in protocol.Ingest
	if _, err := admin.Do(ctx, "POST", "/api/ingest", protocol.CreateIngestRequest{Project: "inbox",
		Briefing: "# Add dark mode\nUsers want a dark theme."}, &in); err != nil {
		t.Fatal(err)
	}
	// Sent without a title: the first line stands in until the worker
	// generates one.
	if in.Title != "Add dark mode" || !in.TitleAuto {
		t.Fatalf("derived title = %q auto=%v", in.Title, in.TitleAuto)
	}
	var runID string
	deadline := time.Now().Add(20 * time.Second)
	for runID == "" && time.Now().Before(deadline) {
		var list []protocol.Ingest
		admin.Do(ctx, "GET", "/api/ingest?project=inbox", nil, &list)
		if len(list) == 1 && list[0].Status == "done" {
			runID = list[0].RunID
			if list[0].TaskKey != "5" || list[0].Title != "Adicionar tema escuro ao app" {
				t.Fatalf("task key = %s, title = %q", list[0].TaskKey, list[0].Title)
			}
		} else if len(list) == 1 && list[0].Status == "failed" {
			t.Fatalf("ingest failed: %s", list[0].Error)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if runID == "" {
		t.Fatal("ingest did not produce a run")
	}
	mu.Lock()
	if created["title"] != "Adicionar tema escuro ao app" || fmt.Sprint(created["labels"]) != "[ai-agent]" || fmt.Sprint(created["assignees"]) != "[me]" {
		t.Errorf("created issue = %v", created)
	}
	mu.Unlock()

	type detail struct {
		Run         protocol.Run `json:"run"`
		ApprovalKey string       `json:"approval_key"`
	}
	var d detail
	for time.Now().Before(deadline) {
		admin.Do(ctx, "GET", "/api/runs/"+runID, nil, &d)
		if d.Run.WaitingFor == "input" {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if d.Run.TaskTitle != "Adicionar tema escuro ao app" {
		t.Fatalf("run task_title = %q", d.Run.TaskTitle)
	}
	if d.ApprovalKey != "ask#1" {
		t.Fatalf("run not waiting for input: %+v key=%q", d.Run, d.ApprovalKey)
	}
	if _, err := admin.Do(ctx, "POST", "/api/runs/"+runID+"/decision", protocol.Decision{Approved: true, Answers: []string{"settings page"}}, nil); err != nil {
		t.Fatal(err)
	}
	for time.Now().Before(deadline) {
		admin.Do(ctx, "GET", "/api/runs/"+runID, nil, &d)
		if protocol.Terminal(d.Run.Status) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if d.Run.Status != protocol.StatusSucceeded {
		t.Fatalf("run = %+v", d.Run)
	}
	// The Inbox origin survives the task refresh from the tracker.
	if !strings.Contains(string(d.Run.State), `"origin":"ingest"`) {
		t.Errorf("state lost origin: %s", d.Run.State)
	}
	mu.Lock()
	defer mu.Unlock()
	body := fmt.Sprint(patched["body"])
	if !strings.Contains(body, "Dark mode on settings page") || !strings.Contains(body, "Users want a dark theme.") {
		t.Errorf("patched body = %q", body)
	}
	if len(comments) != 1 || !strings.Contains(comments[0], "Which pages?") {
		t.Errorf("comments = %v", comments)
	}
}

// TestIngestInternalOnly: with external_writes mode internal, a briefing
// becomes an internal task and run; the tracker API is never called.
func TestIngestInternalOnly(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected external write: %s %s", r.Method, r.URL.Path)
		}
		w.Write([]byte(`{"items":[]}`))
	}))
	defer gh.Close()
	root := t.TempDir()
	proj := filepath.Join(root, "projects", "secret")
	writeFile(t, filepath.Join(proj, "project.yaml"), `
id: secret
tracker: {type: github_issues, owner: o, repo: r, api_url: `+gh.URL+`, token: secret:T}
ingest: {enabled: true, review_spec: false}
external_writes: {mode: internal}
intake: {auto_start: true}
repos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]
`)
	writeFile(t, filepath.Join(proj, "workflow.yaml"), `
steps:
  - {id: start, type: tracker.transition, with: {to: "label:in-progress"}}
  - {id: ask, type: ask, with: {questions: ["Scope?"], post_to_tracker: true}}
  - {id: spec, type: task.update, with: {description: "spec for {{.Task.Title}}", sync: description}}
`)
	adminTok, wTok := strings.Repeat("x", 20), strings.Repeat("y", 20)
	t.Setenv("T_ADMIN3", adminTok)
	t.Setenv("T_WK3", wTok)
	writeFile(t, filepath.Join(root, "wk", "secrets", "secret.env"), "T=tok\n")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := New(&Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_ADMIN3", Workers: map[string]string{"wk": "osenv:T_WK3"}}, log)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w, _ := worker.New(&worker.Config{Server: ts.URL, Token: "osenv:T_WK3", Name: "wk", DataDir: filepath.Join(root, "wk")}, log)
	w.TitleAgent = titleAgent("")
	go w.Run(ctx)
	admin := client.New(ts.URL, adminTok)
	admin.Do(ctx, "POST", "/api/ingest", protocol.CreateIngestRequest{Project: "secret", Briefing: "Confidential feature"}, nil)

	deadline := time.Now().Add(20 * time.Second)
	var in protocol.Ingest
	for time.Now().Before(deadline) {
		var list []protocol.Ingest
		admin.Do(ctx, "GET", "/api/ingest", nil, &list)
		if len(list) == 1 && list[0].RunID != "" {
			in = list[0]
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !strings.HasPrefix(in.TaskKey, "IN-") || in.TaskURL != "" {
		t.Fatalf("ingest = %+v", in)
	}
	var d struct {
		Run         protocol.Run `json:"run"`
		ApprovalKey string       `json:"approval_key"`
	}
	for time.Now().Before(deadline) {
		admin.Do(ctx, "GET", "/api/runs/"+in.RunID, nil, &d)
		if d.ApprovalKey != "" {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	admin.Do(ctx, "POST", "/api/runs/"+in.RunID+"/decision", protocol.Decision{Approved: true, Answers: []string{"all"}}, nil)
	for time.Now().Before(deadline) {
		admin.Do(ctx, "GET", "/api/runs/"+in.RunID, nil, &d)
		if protocol.Terminal(d.Run.Status) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if d.Run.Status != protocol.StatusSucceeded {
		t.Fatalf("run = %+v", d.Run)
	}
	st := string(d.Run.State)
	for _, want := range []string{`"internal":true`, `"origin":"ingest"`, `"spec":"spec for Confidential feature"`, `"kind":"task_status"`, `"kind":"task_comments"`, `"kind":"task_fields"`} {
		if !strings.Contains(st, want) {
			t.Errorf("state missing %s: %s", want, st)
		}
	}
}
