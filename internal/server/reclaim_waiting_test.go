package server

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
)

func TestReclaimedApprovalAcceptsDecision(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "projects", "acme")
	writeFile(t, filepath.Join(proj, "project.yaml"), "id: acme\ntracker: {type: none}\n")
	writeFile(t, filepath.Join(proj, "workflow.yaml"), "steps:\n  - {id: approve, type: approval}\n")
	adminTok, wTok := strings.Repeat("a", 20), strings.Repeat("b", 20)
	t.Setenv("T_ADMIN", adminTok)
	t.Setenv("T_W1", wTok)
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_ADMIN", Workers: map[string]string{"w1": "osenv:T_W1"}}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	ctx := context.Background()
	admin, worker := client.New(ts.URL, adminTok), client.New(ts.URL, wTok)

	run, err := s.store.CreateRun(store.NewRun{Project: "acme", Task: model.Task{Key: "ACME-1", Title: "t"}, Status: model.StatusQueued})
	if err != nil || run == nil {
		t.Fatalf("create run: %v", err)
	}
	if l, err := s.store.Lease("w1", "", []string{"acme"}, -time.Minute, time.Minute, nil, store.Yield{}); err != nil || l == nil || l.ID != run.ID {
		t.Fatalf("lease: %v %v", l, err)
	}
	if err := s.store.UpdateRun(run.ID, "w1", protocol.RunUpdate{Status: model.StatusRunning, CurrentStep: "approve",
		WaitingFor: "approval", Message: "Approve deploy?", State: []byte(`{"visits":{"approve":1}}`)}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.store.RequeueExpired(); err != nil || n != 1 {
		t.Fatalf("requeue: %d %v", n, err)
	}
	var hb protocol.HeartbeatResponse
	if _, err := worker.Do(ctx, "POST", "/api/worker/heartbeat",
		protocol.HeartbeatRequest{Hostname: "h", ActiveRuns: []string{run.ID}}, &hb); err != nil {
		t.Fatal(err)
	}
	for _, id := range hb.Cancel {
		if id == run.ID {
			t.Fatalf("reclaimed run told to stop: %+v", hb)
		}
	}

	var d struct {
		Run         protocol.Run `json:"run"`
		ApprovalKey string       `json:"approval_key"`
	}
	if _, err := admin.Do(ctx, "GET", "/api/runs/"+run.ID, nil, &d); err != nil {
		t.Fatal(err)
	}
	if d.ApprovalKey != "approve#1" || d.Run.Status != model.StatusRunning || d.Run.WaitingFor != "approval" || d.Run.Message != "Approve deploy?" {
		t.Fatalf("after reclaim: key=%q run=%s %q %q", d.ApprovalKey, d.Run.Status, d.Run.WaitingFor, d.Run.Message)
	}
	if gotBody, err := admin.Do(ctx, "POST", "/api/runs/"+run.ID+"/decision", protocol.Decision{Key: "approve#1", Approved: true}, nil); err != nil || gotBody {
		t.Fatalf("decision: want 204, body=%v err=%v", gotBody, err)
	}
	var c protocol.Control
	if _, err := worker.Do(ctx, "GET", "/api/worker/runs/"+run.ID+"/control", nil, &c); err != nil {
		t.Fatal(err)
	}
	if dec, ok := c.Decisions["approve#1"]; !ok || !dec.Approved {
		t.Fatalf("control: %+v", c)
	}
}

func TestLeaseSkipsRunWorkerStillExecutes(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "projects", "acme")
	writeFile(t, filepath.Join(proj, "project.yaml"), "id: acme\ntracker: {type: none}\nhosts: [w1]\nrepos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]\n")
	writeFile(t, filepath.Join(proj, "workflow.yaml"), "steps:\n  - {id: ask, type: approval}\n")
	adminTok, wTok := strings.Repeat("a", 20), strings.Repeat("b", 20)
	t.Setenv("T_ADMIN_SK", adminTok)
	t.Setenv("T_W1_SK", wTok)
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_ADMIN_SK", Workers: map[string]string{"w1": "osenv:T_W1_SK"}}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	ctx := context.Background()
	worker := client.New(ts.URL, wTok)

	run, err := s.store.CreateRun(store.NewRun{Project: "acme", Task: model.Task{Key: "ACME-1", Title: "t"}, Status: model.StatusQueued})
	if err != nil || run == nil {
		t.Fatalf("create run: %v", err)
	}
	if l, err := s.store.Lease("w1", "", []string{"acme"}, -time.Minute, time.Minute, nil, store.Yield{}); err != nil || l == nil || l.ID != run.ID {
		t.Fatalf("lease: %v %v", l, err)
	}
	if err := s.store.UpdateRun(run.ID, "w1", protocol.RunUpdate{Status: model.StatusRunning, CurrentStep: "ask",
		WaitingFor: "input", Message: "Which option?"}); err != nil {
		t.Fatal(err)
	}
	beat := func() {
		t.Helper()
		var hb protocol.HeartbeatResponse
		if _, err := worker.Do(ctx, "POST", "/api/worker/heartbeat",
			protocol.HeartbeatRequest{Hostname: "h", ActiveRuns: []string{run.ID}, Capacity: 2}, &hb); err != nil {
			t.Fatal(err)
		}
	}
	beat()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(cfg.DataDir, "drover.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE runs SET lease_until=0 WHERE id=?`, run.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := s.store.RequeueExpired(); err != nil || n != 1 {
		t.Fatalf("requeue: %d %v", n, err)
	}
	if _, ok := s.bundle("acme"); !ok {
		t.Fatalf("acme not loaded: %v", s.projects["acme"].err)
	}
	if l, err := s.store.Lease("w1", "", []string{"acme"}, store.RunLease, store.RunSticky, nil, s.leaseYield("w1")); err != nil || l != nil {
		t.Fatalf("worker still executing the run leased it again: %v %v", l, err)
	}
	beat()
	got, err := s.store.GetRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.StatusRunning || got.WaitingFor != "input" || got.Message != "Which option?" {
		t.Fatalf("after reclaim: %s %q %q", got.Status, got.WaitingFor, got.Message)
	}
}
