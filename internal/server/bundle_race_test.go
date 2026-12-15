package server

import (
	"bytes"
	"encoding/json"
	"errors"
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

// newBundleRaceEnv: two valid projects (acme, beta) served by worker w1.
func newBundleRaceEnv(t *testing.T) (*Server, *httptest.Server, string) {
	t.Helper()
	root := t.TempDir()
	for _, p := range []string{"acme", "beta"} {
		dir := filepath.Join(root, "projects", p)
		writeFile(t, filepath.Join(dir, "project.yaml"), "id: "+p+"\ntracker: {type: none}\nhosts: [w1]\nrepos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]\n")
		writeFile(t, filepath.Join(dir, "workflow.yaml"), "steps:\n  - {id: refine, type: log, with: {message: hi}}\n")
	}
	adminTok, wTok := strings.Repeat("a", 20), strings.Repeat("b", 20)
	t.Setenv("T_ADMIN_BR", adminTok)
	t.Setenv("T_W1_BR", wTok)
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_ADMIN_BR", Workers: map[string]string{"w1": "osenv:T_W1_BR"}}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"acme", "beta"} {
		if _, ok := s.bundle(p); !ok {
			t.Fatalf("%s not loaded: %v", p, s.projects[p].err)
		}
	}
	s.leaseWait = 50 * time.Millisecond
	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)
	return s, ts, wTok
}

// breakProject makes the project's entry bundle-less, like a reload that
// found an invalid project.yaml.
func breakProject(s *Server, id string) {
	s.mu.Lock()
	s.projects[id] = projectEntry{err: errors.New("broken")}
	s.mu.Unlock()
}

// breakOnCall breaks `id` right after the n-th projectsFor call, i.e. between
// the handler's projectsFor filter and its own bundle lookup.
func breakOnCall(s *Server, id string, n int) {
	calls := 0
	s.afterProjectsFor = func() {
		if calls++; calls == n {
			breakProject(s, id)
		}
	}
}

func doWorker(t *testing.T, ts *httptest.Server, tok, method, path string, body any) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, ts.URL+path, rd)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v (handler panicked?)", method, path, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

// TestLeaseBundleLostMidRequest: a project losing its bundle between the
// projectsFor filter and the bundle lookup is skipped, not a panic.
func TestLeaseBundleLostMidRequest(t *testing.T) {
	lease := protocol.LeaseRequest{Projects: []string{"acme", "beta"}}

	t.Run("no runs: 204", func(t *testing.T) {
		s, ts, tok := newBundleRaceEnv(t)
		breakOnCall(s, "beta", 1)
		if code, body := doWorker(t, ts, tok, "POST", "/api/worker/lease", lease); code != http.StatusNoContent {
			t.Fatalf("lease = %d %s, want 204", code, body)
		}
	})

	t.Run("run in valid project: leased", func(t *testing.T) {
		s, ts, tok := newBundleRaceEnv(t)
		run, err := s.store.CreateRun("acme", "ACME-1", "t", "", "", protocol.StatusQueued, []byte(`{"key":"ACME-1"}`))
		if err != nil || run == nil {
			t.Fatalf("create run: %v", err)
		}
		breakOnCall(s, "beta", 1)
		code, body := doWorker(t, ts, tok, "POST", "/api/worker/lease", lease)
		if code != 200 {
			t.Fatalf("lease = %d %s, want 200", code, body)
		}
		var lr protocol.LeaseResponse
		if err := json.Unmarshal(body, &lr); err != nil || lr.Run == nil || lr.Run.ID != run.ID {
			t.Fatalf("lease response %s (err %v), want run %s", body, err, run.ID)
		}
	})

	t.Run("statically bundle-less project", func(t *testing.T) {
		s, ts, tok := newBundleRaceEnv(t)
		breakProject(s, "beta")
		if code, body := doWorker(t, ts, tok, "POST", "/api/worker/lease", lease); code != http.StatusNoContent {
			t.Fatalf("lease = %d %s, want 204", code, body)
		}
	})
}

// TestHeartbeatBundleLostMidRequest: both heartbeat loops (served projects and
// tracker-owned projects) skip a project that lost its bundle.
func TestHeartbeatBundleLostMidRequest(t *testing.T) {
	// call 1 = mine, call 2 = ownedProjects (after resp.Projects is filled)
	for _, n := range []int{1, 2} {
		s, ts, tok := newBundleRaceEnv(t)
		breakOnCall(s, "beta", n)
		code, body := doWorker(t, ts, tok, "POST", "/api/worker/heartbeat", protocol.HeartbeatRequest{Projects: []string{"acme", "beta"}})
		if code != 200 {
			t.Fatalf("call %d: heartbeat = %d %s, want 200", n, code, body)
		}
		var hr protocol.HeartbeatResponse
		if err := json.Unmarshal(body, &hr); err != nil {
			t.Fatal(err)
		}
		if _, ok := hr.Projects["acme"]; !ok {
			t.Fatalf("call %d: acme missing from %v", n, hr.Projects)
		}
		if _, ok := hr.Projects["beta"]; ok && n == 1 {
			t.Fatalf("call %d: bundle-less beta listed in %v", n, hr.Projects)
		}
	}
}

// TestBundleBundleLess: GET /api/worker/bundle/{p} for a bundle-less project
// is the same 403 as an unassigned one.
func TestBundleBundleLess(t *testing.T) {
	s, ts, tok := newBundleRaceEnv(t)
	breakProject(s, "beta")
	if code, body := doWorker(t, ts, tok, "GET", "/api/worker/bundle/beta", nil); code != 403 || !strings.Contains(string(body), "not assigned") {
		t.Fatalf("bundle beta = %d %s, want 403", code, body)
	}
	if code, body := doWorker(t, ts, tok, "GET", "/api/worker/bundle/acme", nil); code != 200 {
		t.Fatalf("bundle acme = %d %s, want 200", code, body)
	}
}
