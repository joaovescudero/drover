package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

// TestRunUpdateRejectsInvalidStatus: a worker may only move its leased run to
// running or a terminal status; anything else is a 400 and leaves the run as is.
func TestRunUpdateRejectsInvalidStatus(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "projects", "acme")
	writeFile(t, filepath.Join(dir, "project.yaml"), "id: acme\ntracker: {type: none}\nhosts: [w1]\n")
	writeFile(t, filepath.Join(dir, "workflow.yaml"), "steps:\n  - {id: refine, type: log, with: {message: hi}}\n")
	adminTok, w1Tok := strings.Repeat("a", 20), strings.Repeat("b", 20)
	t.Setenv("T_ADMIN", adminTok)
	t.Setenv("T_W1", w1Tok)
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_ADMIN", Workers: map[string]string{"w1": "osenv:T_W1"}}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	run, err := s.store.CreateRun("acme", "ACME-1", "t", "", "", protocol.StatusQueued, nil)
	if err != nil || run == nil {
		t.Fatalf("create run: %v", err)
	}
	if got, err := s.store.Lease("w1", "", []string{"acme"}, time.Minute, time.Hour, nil); err != nil || got == nil || got.ID != run.ID {
		t.Fatalf("lease = %+v %v", got, err)
	}
	if err := s.store.UpdateRun(run.ID, "w1", protocol.RunUpdate{Status: protocol.StatusRunning, CurrentStep: "refine", Message: "working"}); err != nil {
		t.Fatal(err)
	}
	before, _ := s.store.GetRun(run.ID)

	post := func(body string) (int, map[string]string) {
		t.Helper()
		req, _ := http.NewRequest("POST", ts.URL+"/api/worker/runs/"+run.ID+"/update", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+w1Tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out := map[string]string{}
		if resp.StatusCode != 204 {
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
				t.Fatalf("decode %d body: %v", resp.StatusCode, err)
			}
		}
		return resp.StatusCode, out
	}

	for _, st := range []string{"", protocol.StatusQueued, "bogus", protocol.StatusPending, "Running", " running"} {
		b, _ := json.Marshal(map[string]string{"status": st, "current_step": "evil", "message": "evil"})
		code, body := post(string(b))
		if code != 400 {
			t.Fatalf("status %q: got %d %v", st, code, body)
		}
		quoted, _ := json.Marshal(st)
		if !strings.Contains(body["error"], string(quoted)) {
			t.Fatalf("status %q: error does not name it: %v", st, body)
		}
		got, _ := s.store.GetRun(run.ID)
		if got.Status != protocol.StatusRunning || got.WorkerID != "w1" || got.CurrentStep != before.CurrentStep ||
			got.Message != before.Message || !got.UpdatedAt.Equal(before.UpdatedAt) {
			t.Fatalf("status %q changed run: %+v", st, got)
		}
	}

	if code, body := post(`{"status":"running","current_step":"implement"}`); code != 204 {
		t.Fatalf("running: got %d %v", code, body)
	}
	if got, _ := s.store.GetRun(run.ID); got.Status != protocol.StatusRunning || got.CurrentStep != "implement" {
		t.Fatalf("after running: %+v", got)
	}
	if code, body := post(`{"status":"succeeded"}`); code != 204 {
		t.Fatalf("succeeded: got %d %v", code, body)
	}
	if got, _ := s.store.GetRun(run.ID); got.Status != protocol.StatusSucceeded {
		t.Fatalf("after succeeded: %+v", got)
	}
}
