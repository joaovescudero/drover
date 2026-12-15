package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/store"
	"github.com/joaovescudero/drover/internal/vcs"
	"github.com/joaovescudero/drover/internal/worker"
)

// closeEnv: project acme (tracker none) and gh (GitHub Issues tracker), both
// served by workers w1 and w2.
type closeEnv struct {
	t    *testing.T
	s    *Server
	ts   *httptest.Server
	toks map[string]string
}

func newCloseEnv(t *testing.T) *closeEnv {
	t.Helper()
	root := t.TempDir()
	for _, p := range []struct{ id, tracker string }{{"acme", "{type: none}"}, {"gh", "{type: github_issues, owner: o, repo: r, token: secret:T}"}} {
		dir := filepath.Join(root, "projects", p.id)
		writeFile(t, filepath.Join(dir, "project.yaml"), "id: "+p.id+"\ntracker: "+p.tracker+"\nrepos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]\n")
		writeFile(t, filepath.Join(dir, "workflow.yaml"), "steps:\n  - {id: build, type: log, with: {message: hi}}\n")
	}
	e := &closeEnv{t: t, toks: map[string]string{"admin": strings.Repeat("a", 20), "w1": strings.Repeat("b", 20), "w2": strings.Repeat("c", 20)}}
	t.Setenv("T_ADMIN", e.toks["admin"])
	t.Setenv("T_W1", e.toks["w1"])
	t.Setenv("T_W2", e.toks["w2"])
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"), AdminToken: "osenv:T_ADMIN",
		Workers: map[string]string{"w1": "osenv:T_W1", "w2": "osenv:T_W2"}}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	e.s = s
	e.ts = httptest.NewServer(s.routes())
	t.Cleanup(e.ts.Close)
	return e
}

func (e *closeEnv) do(who, method, path string, body any) (int, string) {
	e.t.Helper()
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	resp, out := rawReq(e.t, method, e.ts.URL+path, e.toks[who], b)
	return resp.StatusCode, string(out)
}

// run creates a run of project in the given status (failed runs get a PR when pr is set).
func (e *closeEnv) run(project, key, status, pr string) string {
	e.t.Helper()
	r, err := e.s.store.CreateRun(project, key, "t", "", "app", protocol.StatusQueued, nil)
	if err != nil || r == nil {
		e.t.Fatal(r, err)
	}
	if status == protocol.StatusFailed {
		run, err := e.s.store.Lease("w1", "", []string{project}, leaseFor, 0, nil)
		if err != nil || run == nil || run.ID != r.ID {
			e.t.Fatal(run, err)
		}
		if err := e.s.store.UpdateRun(r.ID, "w1", protocol.RunUpdate{Status: status, CurrentStep: "build", Message: "boom", Repo: "app", PRURL: pr}); err != nil {
			e.t.Fatal(err)
		}
	} else if status != protocol.StatusQueued {
		e.s.store.SetStatus(r.ID, store.AnyStatus, status, "", "")
	}
	return r.ID
}

func (e *closeEnv) get(id string) *protocol.Run {
	e.t.Helper()
	r, err := e.s.store.GetRun(id)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func TestCloseEndpoint(t *testing.T) {
	e := newCloseEnv(t)
	if code, _ := e.do("admin", "POST", "/api/runs/nope/close", nil); code != 404 {
		t.Fatalf("missing run: %d", code)
	}
	if code, _ := e.do("w1", "POST", "/api/runs/x/close", nil); code != 401 {
		t.Fatalf("worker token on admin API: %d", code)
	}

	// no tracker, no body, no PR: closed with nothing external to do
	id := e.run("acme", "A-1", protocol.StatusFailed, "")
	if code, body := e.do("admin", "POST", "/api/runs/"+id+"/close", nil); code != 204 {
		t.Fatalf("close: %d %s", code, body)
	}
	if r := e.get(id); r.ClosedAt == nil || r.CloseStatus != protocol.CloseSkipped || r.Status != protocol.StatusFailed {
		t.Fatalf("closed = %+v", r)
	}
	if code, body := e.do("admin", "POST", "/api/runs/"+id+"/close", nil); code != 409 || !strings.Contains(body, "run already closed") {
		t.Fatalf("second close: %d %s", code, body)
	}
	evs, _ := e.s.store.Events(id, 0, 100)
	if len(evs) == 0 || evs[len(evs)-1].Message != "closed by operator" {
		t.Fatalf("events = %+v", evs)
	}
	c, _ := e.s.store.StatusCounts("acme")
	if c["failed"] != 0 || c["closed"] != 1 {
		t.Fatalf("counts = %v", c)
	}

	// tracker task + PR: pending, the PR is closed by default
	id2 := e.run("gh", "#7", protocol.StatusFailed, "https://github.com/o/r/pull/12")
	if code, body := e.do("admin", "POST", "/api/runs/"+id2+"/close", protocol.CloseRequest{Comment: "  obsolete "}); code != 204 {
		t.Fatalf("close: %d %s", code, body)
	}
	r := e.get(id2)
	if r.CloseStatus != protocol.ClosePending || r.CloseComment != "obsolete" {
		t.Fatalf("closed = %+v", r)
	}
	evs, _ = e.s.store.Events(id2, 0, 100)
	if evs[len(evs)-1].Message != "closed by operator: obsolete" {
		t.Fatalf("event = %q", evs[len(evs)-1].Message)
	}

	// no tracker + keep the PR: nothing external
	no := false
	id3 := e.run("acme", "A-3", protocol.StatusFailed, "https://github.com/o/r/pull/13")
	if code, _ := e.do("admin", "POST", "/api/runs/"+id3+"/close", protocol.CloseRequest{ClosePR: &no}); code != 204 {
		t.Fatal(code)
	}
	if r := e.get(id3); r.CloseStatus != protocol.CloseSkipped {
		t.Fatalf("keep-pr close = %+v", r)
	}
	if code, _ := e.do("admin", "POST", "/api/runs/"+id3+"/close", "not an object"); code != 400 {
		t.Fatalf("bad body: %d", code)
	}

	// a closed run is retried as a normal run
	if code, body := e.do("admin", "POST", "/api/runs/"+id3+"/retry", protocol.RetryRequest{}); code != 204 {
		t.Fatalf("retry: %d %s", code, body)
	}
	if r := e.get(id3); r.ClosedAt != nil || r.CloseStatus != "" || r.Status != protocol.StatusQueued {
		t.Fatalf("retried = %+v", r)
	}
	if code, body := e.do("admin", "POST", "/api/runs/"+id3+"/close", nil); code != 409 || !strings.Contains(body, "run not failed") {
		t.Fatalf("close after retry: %d %s", code, body)
	}

	// created last: a queued run would be leased by run() above
	for _, st := range []string{protocol.StatusPending, protocol.StatusQueued, protocol.StatusRunning, protocol.StatusSucceeded, protocol.StatusCancelled} {
		id := e.run("gh", "A-"+st, st, "")
		if code, body := e.do("admin", "POST", "/api/runs/"+id+"/close", nil); code != 409 || !strings.Contains(body, "run not failed") {
			t.Fatalf("%s: %d %s", st, code, body)
		}
	}
}

// TestCloseWorkerFlow: the owner worker hears about the job in the heartbeat,
// claims it, posts events and the result; a failure is retried by closing again.
func TestCloseWorkerFlow(t *testing.T) {
	e := newCloseEnv(t)
	for _, w := range []string{"w1", "w2"} {
		if code, body := e.do(w, "POST", "/api/worker/heartbeat", protocol.HeartbeatRequest{Hostname: w}); code != 200 {
			t.Fatalf("heartbeat %s: %d %s", w, code, body)
		}
	}
	id := e.run("gh", "#7", protocol.StatusFailed, "https://github.com/o/r/pull/12")
	if code, _ := e.do("admin", "POST", "/api/runs/"+id+"/close", protocol.CloseRequest{Comment: "why"}); code != 204 {
		t.Fatal(code)
	}
	var hb protocol.HeartbeatResponse
	_, body := e.do("w1", "POST", "/api/worker/heartbeat", protocol.HeartbeatRequest{Hostname: "w1"})
	json.Unmarshal([]byte(body), &hb)
	if !hb.Close {
		t.Fatalf("owner heartbeat without close: %s", body)
	}
	_, body = e.do("w2", "POST", "/api/worker/heartbeat", protocol.HeartbeatRequest{Hostname: "w2"})
	hb = protocol.HeartbeatResponse{}
	json.Unmarshal([]byte(body), &hb)
	if hb.Close {
		t.Fatal("non-owner told to close")
	}
	_, body = e.do("w2", "GET", "/api/worker/closes", nil)
	if strings.TrimSpace(body) != "[]" {
		t.Fatalf("non-owner claimed: %s", body)
	}
	var jobs []protocol.CloseJob
	_, body = e.do("w1", "GET", "/api/worker/closes", nil)
	json.Unmarshal([]byte(body), &jobs)
	if len(jobs) != 1 || jobs[0].Run.ID != id || !jobs[0].ClosePR || jobs[0].Run.CloseComment != "why" {
		t.Fatalf("jobs = %s", body)
	}
	if r := e.get(id); r.CloseStatus != protocol.CloseProcessing {
		t.Fatalf("claimed = %+v", r)
	}
	// events: the closer may post them even though another worker ran the run
	if r := e.get(id); r.Repo != "app" {
		t.Fatalf("run repo = %q", r.Repo)
	}
	if code, _ := e.do("w2", "POST", "/api/worker/runs/"+id+"/events", []protocol.Event{{Kind: "info", Message: "x"}}); code != 403 {
		t.Fatalf("non-closer events: %d", code)
	}
	if code, _ := e.do("w1", "POST", "/api/worker/runs/"+id+"/events", []protocol.Event{{Kind: "info", Message: "close: commented"}}); code != 204 {
		t.Fatalf("closer events: %d", code)
	}
	if code, _ := e.do("w2", "POST", "/api/worker/closes/"+id+"/result", protocol.CloseResult{OK: true}); code != 409 {
		t.Fatalf("non-holder result: %d", code)
	}
	if code, _ := e.do("w1", "POST", "/api/worker/closes/"+id+"/result", protocol.CloseResult{Error: "github: 500", Done: []string{protocol.CloseStepTaskComment}}); code != 204 {
		t.Fatalf("result: %d", code)
	}
	if r := e.get(id); r.CloseStatus != protocol.CloseFailed || r.CloseError != "github: 500" || r.ClosedAt == nil {
		t.Fatalf("failed close = %+v", r)
	}
	// closing again retries the external part only
	if code, _ := e.do("admin", "POST", "/api/runs/"+id+"/close", nil); code != 204 {
		t.Fatalf("retry close: %d", code)
	}
	if r := e.get(id); r.CloseStatus != protocol.ClosePending || r.CloseError != "" || r.CloseComment != "why" {
		t.Fatalf("retried close = %+v", r)
	}
	jobs = nil
	_, body = e.do("w1", "GET", "/api/worker/closes", nil)
	json.Unmarshal([]byte(body), &jobs)
	if len(jobs) != 1 || len(jobs[0].Done) != 1 || jobs[0].Done[0] != protocol.CloseStepTaskComment {
		t.Fatalf("retried jobs = %s", body)
	}
	notes := []protocol.Note{{Step: "close", Kind: "pr_comments", What: "PR comment", Content: "hi"}}
	if code, _ := e.do("w1", "POST", "/api/worker/closes/"+id+"/result", protocol.CloseResult{OK: true, Notes: notes}); code != 204 {
		t.Fatalf("result: %d", code)
	}
	r := e.get(id)
	if r.CloseStatus != protocol.CloseDone || !strings.Contains(string(r.State), `"pr_comments"`) {
		t.Fatalf("done = %+v %s", r, r.State)
	}
	if code, _ := e.do("w1", "POST", "/api/worker/closes/"+id+"/result", protocol.CloseResult{OK: true}); code != 409 {
		t.Fatalf("second result: %d", code)
	}
}

// TestRetryWhileClosing: a run whose close job a worker holds cannot be
// retried until the worker reports the result.
func TestRetryWhileClosing(t *testing.T) {
	for _, res := range []protocol.CloseResult{{OK: true}, {Error: "github: 500"}} {
		e := newCloseEnv(t)
		e.do("w1", "POST", "/api/worker/heartbeat", protocol.HeartbeatRequest{Hostname: "w1"})
		id := e.run("gh", "#7", protocol.StatusFailed, "https://github.com/o/r/pull/12")
		if code, body := e.do("admin", "POST", "/api/runs/"+id+"/close", protocol.CloseRequest{Comment: "why"}); code != 204 {
			t.Fatalf("close: %d %s", code, body)
		}
		var jobs []protocol.CloseJob
		_, body := e.do("w1", "GET", "/api/worker/closes", nil)
		json.Unmarshal([]byte(body), &jobs)
		if len(jobs) != 1 {
			t.Fatalf("jobs = %s", body)
		}
		if code, body := e.do("admin", "POST", "/api/runs/"+id+"/retry", nil); code != 409 || !strings.Contains(body, "close in progress") {
			t.Fatalf("retry while closing: %d %s", code, body)
		}
		if r := e.get(id); r.Status != protocol.StatusFailed || r.CloseStatus != protocol.CloseProcessing {
			t.Fatalf("blocked retry changed the run: %+v", r)
		}
		if code, body := e.do("w1", "POST", "/api/worker/closes/"+id+"/result", res); code != 204 {
			t.Fatalf("result: %d %s", code, body)
		}
		if code, body := e.do("admin", "POST", "/api/runs/"+id+"/retry", nil); code != 204 {
			t.Fatalf("retry after result: %d %s", code, body)
		}
		if r := e.get(id); r.Status != protocol.StatusQueued || r.ClosedAt != nil || r.CloseStatus != "" {
			t.Fatalf("retried = %+v", r)
		}
	}
	e := newCloseEnv(t)
	if code, _ := e.do("admin", "POST", "/api/runs/nope/retry", nil); code != 404 {
		t.Fatalf("missing run: %d", code)
	}
}

// closePRVCS records the PR writes of a close job.
type closePRVCS struct {
	vcs.Provider
	mu       sync.Mutex
	comments []string
	closed   bool
}

func (f *closePRVCS) GetPR(_ context.Context, id string) (*model.PullRequest, error) {
	return &model.PullRequest{ID: id, Number: 12, URL: "https://github.com/o/r/pull/" + id, State: "open"}, nil
}
func (f *closePRVCS) Comment(_ context.Context, _ *model.PullRequest, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.comments = append(f.comments, body)
	return nil
}
func (f *closePRVCS) ClosePR(context.Context, *model.PullRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

// TestCloseE2E: a real worker picks the close job from its heartbeat,
// comments on and closes the PR, and reports done with its events.
func TestCloseE2E(t *testing.T) {
	e := newCloseEnv(t)
	id := e.run("acme", "A-1", protocol.StatusFailed, "https://github.com/o/r/pull/12")
	if code, _ := e.do("admin", "POST", "/api/runs/"+id+"/close", protocol.CloseRequest{Comment: "obsolete"}); code != 204 {
		t.Fatal(code)
	}
	if r := e.get(id); r.CloseStatus != protocol.ClosePending {
		t.Fatalf("closed = %+v", r)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w, err := worker.New(&worker.Config{Server: e.ts.URL, Token: "osenv:T_W1", Name: "w1", DataDir: filepath.Join(t.TempDir(), "w1"),
		Capacity: 1, HeartbeatInterval: 50 * time.Millisecond}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	fake := &closePRVCS{}
	w.NewVCS = func(config.RepoConfig, *secrets.Resolver) (vcs.Provider, error) { return fake, nil }
	go w.Run(ctx)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && e.get(id).CloseStatus != protocol.CloseDone {
		time.Sleep(50 * time.Millisecond)
	}
	r := e.get(id)
	if r.CloseStatus != protocol.CloseDone {
		t.Fatalf("close = %+v", r)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if !fake.closed || len(fake.comments) != 1 || !strings.Contains(fake.comments[0], "Motivo: obsolete") {
		t.Fatalf("PR closed=%v comments=%v", fake.closed, fake.comments)
	}
	evs, _ := e.s.store.Events(id, 0, 100)
	var log []string
	for _, ev := range evs {
		log = append(log, ev.Message)
	}
	if all := strings.Join(log, "\n"); !strings.Contains(all, "close: PR closed") || !strings.Contains(all, "close: no tracker") {
		t.Fatalf("events:\n%s", all)
	}
}
