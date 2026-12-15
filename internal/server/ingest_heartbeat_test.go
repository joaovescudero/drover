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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/worker"
)

// TestSlowIngestKeepsHeartbeat: while the tracker blocks the creation of an
// ingest's task for many heartbeat intervals, the worker keeps heartbeating,
// its active run keeps its lease, no second ingest pass starts, and the
// in-flight ingest stays fresh so another worker cannot take it over.
func TestSlowIngestKeepsHeartbeat(t *testing.T) {
	const interval = 100 * time.Millisecond
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	var creates atomic.Int32
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "POST" && r.URL.Path == "/repos/o/r/issues":
			creates.Add(1)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"number": 7, "title": "Slow", "html_url": "https://gh/o/r/issues/7", "state": "open"})
		case r.Method == "GET" && r.URL.Path == "/repos/o/r/issues/1":
			json.NewEncoder(w).Encode(map[string]any{"number": 1, "title": "Gate", "html_url": "https://gh/o/r/issues/1", "state": "open"})
		case r.URL.Path == "/user":
			w.Write([]byte(`{"login":"me"}`))
		case r.Method == "GET":
			w.Write([]byte(`[]`))
		default:
			w.Write([]byte(`{}`))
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
ingest: {enabled: true, start_run: false, review_spec: false}
intake: {enabled: false}
repos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]
`)
	writeFile(t, filepath.Join(proj, "workflow.yaml"), "steps:\n  - {id: gate, type: approval}\n")
	adminTok, wTok := strings.Repeat("a", 20), strings.Repeat("w", 20)
	t.Setenv("T_ADMIN_SLOW", adminTok)
	t.Setenv("T_WK_SLOW", wTok)
	writeFile(t, filepath.Join(root, "wk", "secrets", "inbox.env"), "T=ghtoken\n")
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_ADMIN_SLOW", Workers: map[string]string{"wk": "osenv:T_WK_SLOW"}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := New(cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.bundle("inbox"); !ok {
		t.Fatalf("bundle not loaded: %v", s.projects["inbox"].err)
	}
	var heartbeats, claims atomic.Int32
	routes := s.routes()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/worker/heartbeat":
			heartbeats.Add(1)
		case r.Method == "GET" && r.URL.Path == "/api/worker/ingest":
			claims.Add(1)
		}
		routes.ServeHTTP(w, r)
	}))
	defer ts.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	wk, err := worker.New(&worker.Config{Server: ts.URL, Token: "osenv:T_WK_SLOW", Name: "wk",
		DataDir: filepath.Join(root, "wk"), Capacity: 2, HeartbeatInterval: interval}, log)
	if err != nil {
		t.Fatal(err)
	}
	wk.TitleAgent = titleAgent("")
	go wk.Run(ctx)

	// An active run on the worker, parked at an approval gate.
	admin := client.New(ts.URL, adminTok)
	var run protocol.Run
	if _, err := admin.Do(ctx, "POST", "/api/runs", protocol.CreateRunRequest{Project: "inbox", TaskKey: "1", Start: true}, &run); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "run waiting at the gate", func() bool {
		r, _ := s.store.GetRun(run.ID)
		return r.Status == protocol.StatusRunning && r.WaitingFor == "approval"
	})

	var in protocol.Ingest
	if _, err := admin.Do(ctx, "POST", "/api/ingest", protocol.CreateIngestRequest{Project: "inbox",
		Briefing: "# Slow\nThe tracker hangs."}, &in); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "issue creation to start", func() bool { return creates.Load() == 1 })

	hb0, claims0 := heartbeats.Load(), claims.Load()
	r0, _ := s.store.GetRun(run.ID)
	in0, _ := s.store.GetIngest(in.ID)
	time.Sleep(12 * interval)

	if n := heartbeats.Load() - hb0; n < 5 {
		t.Errorf("only %d heartbeats during the slow ingest, want ~12", n)
	}
	if n := claims.Load() - claims0; n != 0 {
		t.Errorf("%d more ingest claims while a pass was running", n)
	}
	if n := creates.Load(); n != 1 {
		t.Errorf("issue created %d times, want 1", n)
	}
	if n, err := s.store.RequeueExpired(); err != nil || n != 0 {
		t.Errorf("requeue expired: %d %v", n, err)
	}
	r1, _ := s.store.GetRun(run.ID)
	if r1.Status != protocol.StatusRunning || r1.WorkerID != "wk" || !r1.LeaseUntil.After(r0.LeaseUntil) {
		t.Errorf("run lease not renewed: before %v, after %+v", r0.LeaseUntil, r1)
	}
	in1, _ := s.store.GetIngest(in.ID)
	if in1.Status != "processing" || in1.WorkerID != "wk" || !in1.UpdatedAt.After(in0.UpdatedAt) {
		t.Errorf("in-flight ingest not refreshed: before %v, after %+v", in0.UpdatedAt, in1)
	}
	var workers []protocol.Worker
	if workers, err = s.store.Workers(onlineWithin); err != nil || len(workers) != 1 || !workers[0].Online ||
		time.Since(workers[0].LastSeen) > 5*interval {
		t.Errorf("worker not seen recently: %+v %v", workers, err)
	}

	unblock()
	waitFor(t, 10*time.Second, "ingest done", func() bool {
		got, _ := s.store.GetIngest(in.ID)
		return got.Status == "done" && got.TaskKey == "7"
	})
	if n := creates.Load(); n != 1 {
		t.Errorf("issue created %d times, want 1", n)
	}
}

func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
