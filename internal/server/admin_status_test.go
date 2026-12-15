package server

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/protocol"
)

type adminStatusEnv struct {
	t        *testing.T
	s        *Server
	ts       *httptest.Server
	adminTok string
	w1Tok    string
}

func newAdminStatusEnv(t *testing.T) *adminStatusEnv {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "projects", "acme")
	writeFile(t, filepath.Join(dir, "project.yaml"), "id: acme\ntracker: {type: none}\nhosts: [w1]\nrepos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]\n")
	writeFile(t, filepath.Join(dir, "workflow.yaml"), "steps:\n  - {id: refine, type: log, with: {message: hi}}\n")
	e := &adminStatusEnv{t: t, adminTok: strings.Repeat("a", 20), w1Tok: strings.Repeat("b", 20)}
	t.Setenv("T_ADMIN", e.adminTok)
	t.Setenv("T_W1", e.w1Tok)
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_ADMIN", Workers: map[string]string{"w1": "osenv:T_W1"}}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	e.s = s
	e.ts = httptest.NewServer(s.routes())
	t.Cleanup(e.ts.Close)
	return e
}

func (e *adminStatusEnv) post(tok, path string, body any, out any) int {
	e.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		json.NewEncoder(&buf).Encode(body)
	}
	req, _ := http.NewRequest("POST", e.ts.URL+path, &buf)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil && resp.StatusCode == 200 {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			e.t.Fatalf("decode %s: %v", path, err)
		}
	}
	return resp.StatusCode
}

func (e *adminStatusEnv) admin(id, action string) int {
	e.t.Helper()
	return e.post(e.adminTok, "/api/runs/"+id+"/"+action, nil, nil)
}

func (e *adminStatusEnv) run(id string) *protocol.Run {
	e.t.Helper()
	r, err := e.s.store.GetRun(id)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *adminStatusEnv) create(status string) *protocol.Run {
	e.t.Helper()
	r, err := e.s.store.CreateRun("acme", "ACME-"+status, "t", "", "", status, []byte(`{"key":"ACME-1"}`))
	if err != nil || r == nil {
		e.t.Fatalf("create run: %v", err)
	}
	return r
}

// TestCancelLeasedRunSetsFlag: a cancel that lands after the worker leased
// the run keeps it running and flags it for the worker's next heartbeat.
func TestCancelLeasedRunSetsFlag(t *testing.T) {
	e := newAdminStatusEnv(t)
	run := e.create(protocol.StatusQueued)
	var lr protocol.LeaseResponse
	if code := e.post(e.w1Tok, "/api/worker/lease", protocol.LeaseRequest{Projects: []string{"acme"}}, &lr); code != 200 || lr.Run == nil || lr.Run.ID != run.ID {
		t.Fatalf("lease: %d %+v", code, lr.Run)
	}
	if code := e.admin(run.ID, "cancel"); code != 204 {
		t.Fatalf("cancel = %d", code)
	}
	if r := e.run(run.ID); r.Status != protocol.StatusRunning || r.WorkerID != "w1" {
		t.Fatalf("after cancel: %+v", r)
	}
	var hb protocol.HeartbeatResponse
	if code := e.post(e.w1Tok, "/api/worker/heartbeat", protocol.HeartbeatRequest{ActiveRuns: []string{run.ID}}, &hb); code != 200 {
		t.Fatalf("heartbeat = %d", code)
	}
	if !slices.Contains(hb.Cancel, run.ID) {
		t.Fatalf("heartbeat cancel = %v", hb.Cancel)
	}

	// Retry on the running run: 409, nothing changes, the flag survives.
	if code := e.post(e.adminTok, "/api/runs/"+run.ID+"/retry", protocol.RetryRequest{FromStep: "refine"}, nil); code != 409 {
		t.Fatalf("retry running = %d", code)
	}
	if r := e.run(run.ID); r.Status != protocol.StatusRunning || r.StartStep != "" {
		t.Fatalf("after retry: %+v", r)
	}
	if c, _ := e.s.store.Control(run.ID); !c.Cancelled {
		t.Fatal("failed retry dropped the cancel flag")
	}

	// Once finished, the cancel finds a terminal run.
	if err := e.s.store.UpdateRun(run.ID, "w1", protocol.RunUpdate{Status: protocol.StatusCancelled}); err != nil {
		t.Fatal(err)
	}
	if code := e.admin(run.ID, "cancel"); code != 409 {
		t.Fatalf("cancel finished = %d", code)
	}
	// Retry of the terminal run requeues it from the requested step and clears the flag.
	if code := e.post(e.adminTok, "/api/runs/"+run.ID+"/retry", protocol.RetryRequest{FromStep: "refine"}, nil); code != 204 {
		t.Fatalf("retry terminal = %d", code)
	}
	if r := e.run(run.ID); r.Status != protocol.StatusQueued || r.StartStep != "refine" {
		t.Fatalf("after retry: %+v", r)
	}
	if c, _ := e.s.store.Control(run.ID); c.Cancelled {
		t.Fatal("retry kept the cancel flag")
	}
}

// TestCancelThenStartConflicts: a cancelled run is never queued by a late start.
func TestCancelThenStartConflicts(t *testing.T) {
	e := newAdminStatusEnv(t)
	run := e.create(protocol.StatusPending)
	if code := e.admin(run.ID, "cancel"); code != 204 {
		t.Fatalf("cancel = %d", code)
	}
	if code := e.admin(run.ID, "start"); code != 409 {
		t.Fatalf("start = %d", code)
	}
	if r := e.run(run.ID); r.Status != protocol.StatusCancelled {
		t.Fatalf("status = %s", r.Status)
	}
}

func TestStartPendingRun(t *testing.T) {
	e := newAdminStatusEnv(t)
	run := e.create(protocol.StatusPending)
	if code := e.admin(run.ID, "start"); code != 204 {
		t.Fatalf("start = %d", code)
	}
	if r := e.run(run.ID); r.Status != protocol.StatusQueued {
		t.Fatalf("status = %s", r.Status)
	}
	if code := e.admin(run.ID, "start"); code != 409 {
		t.Fatalf("second start = %d", code)
	}
}

func TestAdminStatusUnknownRun(t *testing.T) {
	e := newAdminStatusEnv(t)
	for _, action := range []string{"start", "cancel", "retry"} {
		if code := e.admin("does-not-exist", action); code != 404 {
			t.Fatalf("%s unknown = %d", action, code)
		}
	}
}
