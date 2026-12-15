package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/protocol"
)

// TestControlOwnership: GET /api/worker/runs/{id}/control only serves the
// worker holding the run; other workers get 403 without any decision data and
// unknown runs get 404.
func TestControlOwnership(t *testing.T) {
	root := t.TempDir()
	for _, p := range []struct{ id, host string }{{"acme", "w1"}, {"beta", "w2"}} {
		dir := filepath.Join(root, "projects", p.id)
		writeFile(t, filepath.Join(dir, "project.yaml"), "id: "+p.id+"\ntracker: {type: none}\nhosts: ["+p.host+"]\n")
		writeFile(t, filepath.Join(dir, "workflow.yaml"), "steps:\n  - {id: refine, type: log, with: {message: hi}}\n")
	}
	adminTok, w1Tok, w2Tok := strings.Repeat("a", 20), strings.Repeat("b", 20), strings.Repeat("c", 20)
	t.Setenv("T_ADMIN", adminTok)
	t.Setenv("T_W1", w1Tok)
	t.Setenv("T_W2", w2Tok)
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_ADMIN", Workers: map[string]string{"w1": "osenv:T_W1", "w2": "osenv:T_W2"}}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	ctx := context.Background()

	run, err := s.store.CreateRun("acme", "ACME-1", "t", "", "", protocol.StatusQueued, nil)
	if err != nil || run == nil {
		t.Fatalf("create run: %v", err)
	}

	get := func(tok, id string) (int, map[string]json.RawMessage) {
		t.Helper()
		req, _ := http.NewRequest("GET", ts.URL+"/api/worker/runs/"+id+"/control", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body := map[string]json.RawMessage{}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return resp.StatusCode, body
	}
	expectDenied := func(tok, label string) {
		t.Helper()
		code, body := get(tok, run.ID)
		if code != 403 || string(body["error"]) != `"run not leased by this worker"` {
			t.Fatalf("%s: got %d %v", label, code, body)
		}
		if _, ok := body["cancelled"]; ok {
			t.Fatalf("%s: leaked cancelled: %v", label, body)
		}
		if _, ok := body["decisions"]; ok {
			t.Fatalf("%s: leaked decisions: %v", label, body)
		}
	}
	expectOwner := func(label string) {
		t.Helper()
		code, body := get(w1Tok, run.ID)
		if code != 200 {
			t.Fatalf("%s: owner got %d %v", label, code, body)
		}
		var c protocol.Control
		raw, _ := json.Marshal(body)
		if err := json.Unmarshal(raw, &c); err != nil {
			t.Fatal(err)
		}
		d, ok := c.Decisions["approve#1"]
		if !c.Cancelled || !ok || d.Comment != "secret comment" || len(d.Answers) != 1 || d.Answers[0] != "a1" {
			t.Fatalf("%s: owner control: %+v", label, c)
		}
	}

	// Not leased yet: nobody may read it.
	expectDenied(w1Tok, "unleased w1")
	expectDenied(w2Tok, "unleased w2")

	if l, err := s.store.Lease("w1", "", []string{"acme"}, -time.Minute, time.Minute, nil); err != nil || l == nil || l.ID != run.ID {
		t.Fatalf("lease: %v %v", l, err)
	}
	// The run must be waiting on approve#1 for the decision to be accepted.
	if err := s.store.UpdateRun(run.ID, "w1", protocol.RunUpdate{Status: protocol.StatusRunning, CurrentStep: "approve",
		WaitingFor: "approval", State: []byte(`{"visits":{"approve":1}}`)}); err != nil {
		t.Fatal(err)
	}
	admin := client.New(ts.URL, adminTok)
	if _, err := admin.Do(ctx, "POST", "/api/runs/"+run.ID+"/decision",
		protocol.Decision{Key: "approve#1", Approved: true, Comment: "secret comment", Answers: []string{"a1"}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.store.Cancel(run.ID); err != nil {
		t.Fatal(err)
	}

	expectDenied(w2Tok, "cross-worker")
	if _, err := client.New(ts.URL, w2Tok).Do(ctx, "GET", "/api/worker/runs/"+run.ID+"/control", nil, nil); err == nil {
		t.Fatal("client: cross-worker control should fail")
	}
	expectOwner("running")

	// The lease was taken already expired: requeue keeps worker_id, so the
	// owner can still poll while the run is transiently queued.
	if n, err := s.store.RequeueExpired(); err != nil || n != 1 {
		t.Fatalf("requeue: %d %v", n, err)
	}
	if r, _ := s.store.GetRun(run.ID); r.Status != protocol.StatusQueued || r.WorkerID != "w1" {
		t.Fatalf("after requeue: %+v", r)
	}
	expectOwner("requeued")
	expectDenied(w2Tok, "requeued cross-worker")

	// Terminal runs keep worker_id: the owner can still read its control.
	if l, err := s.store.Lease("w1", "", []string{"acme"}, time.Minute, time.Minute, nil); err != nil || l == nil || l.ID != run.ID {
		t.Fatalf("re-lease: %v %v", l, err)
	}
	if err := s.store.UpdateRun(run.ID, "w1", protocol.RunUpdate{Status: protocol.StatusCancelled}); err != nil {
		t.Fatal(err)
	}
	expectOwner("terminal")
	expectDenied(w2Tok, "terminal cross-worker")

	if code, body := get(w1Tok, "does-not-exist"); code != 404 || string(body["error"]) != `"run not found"` {
		t.Fatalf("unknown run: %d %v", code, body)
	}
}
