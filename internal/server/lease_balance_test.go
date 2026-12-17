package server

import (
	"database/sql"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
)

func TestLeaseBalancesWorkers(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "projects", "acme")
	writeFile(t, filepath.Join(dir, "project.yaml"), "id: acme\ntracker: {type: none}\nhosts: [w1, w2]\nrepos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]\n")
	writeFile(t, filepath.Join(dir, "workflow.yaml"), "steps:\n  - {id: refine, type: log, with: {message: hi}}\n")
	t.Setenv("T_ADMIN_LB", strings.Repeat("a", 20))
	t.Setenv("T_W1_LB", strings.Repeat("b", 20))
	t.Setenv("T_W2_LB", strings.Repeat("c", 20))
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_ADMIN_LB", Workers: map[string]string{"w1": "osenv:T_W1_LB", "w2": "osenv:T_W2_LB"}}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(cfg.DataDir, "drover.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	osOf := map[string]string{"w1": "darwin", "w2": "linux"}
	beat := func(id string, active int) {
		t.Helper()
		runs := make([]string, active)
		for i := range runs {
			runs[i] = "x" + string(rune('a'+i))
		}
		if err := s.store.Heartbeat(id, protocol.HeartbeatRequest{Hostname: id, OS: osOf[id], ActiveRuns: runs, Capacity: 10}); err != nil {
			t.Fatal(err)
		}
	}
	lease := func(id string) *protocol.Run {
		t.Helper()
		r, err := s.store.Lease(id, osOf[id], []string{"acme"}, time.Minute, store.RunSticky, nil, s.leaseYield(id))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	run, err := s.store.CreateRun(store.NewRun{Project: "acme", Task: model.Task{Key: "A-1", Title: "t"}, Status: model.StatusQueued})
	if err != nil {
		t.Fatal(err)
	}

	beat("w1", 5)
	beat("w2", 0)
	if _, ok := s.bundle("acme"); !ok {
		t.Fatalf("acme not loaded: %v", s.projects["acme"].err)
	}
	if r := lease("w1"); r != nil {
		t.Fatalf("busy w1 leased %s while idle w2 has room", r.ID)
	}
	beat("w2", 5)
	if y := s.leaseYield("w1"); len(y.Projects["acme"]) > 0 {
		t.Fatal("w1 yields to an equally loaded w2")
	}
	beat("w2", 10)
	beat("w1", 11)
	if y := s.leaseYield("w1"); len(y.Projects["acme"]) > 0 {
		t.Fatal("w1 yields to a full w2")
	}
	beat("w1", 5)
	beat("w2", 0)
	if r := lease("w2"); r == nil || r.ID != run.ID {
		t.Fatalf("idle w2 lease: %v", r)
	}

	run2, _ := s.store.CreateRun(store.NewRun{Project: "acme", Task: model.Task{Key: "A-2", Title: "t"}, Status: model.StatusQueued})
	if _, err := db.Exec(`UPDATE runs SET updated_at=? WHERE id=?`, time.Now().Add(-yieldGrace-time.Second).UnixMilli(), run2.ID); err != nil {
		t.Fatal(err)
	}
	if r := lease("w1"); r == nil || r.ID != run2.ID {
		t.Fatalf("w1 after grace: %v", r)
	}

	run3, _ := s.store.CreateRun(store.NewRun{Project: "acme", Task: model.Task{Key: "A-3", Title: "t"}, Status: model.StatusQueued})
	if _, err := db.Exec(`UPDATE runs SET worker_id='w1' WHERE id=?`, run3.ID); err != nil {
		t.Fatal(err)
	}
	if r := lease("w1"); r == nil || r.ID != run3.ID {
		t.Fatalf("pinned run: %v", r)
	}

	run4, _ := s.store.CreateRun(store.NewRun{Project: "acme", Task: model.Task{Key: "A-4", Title: "t"}, Status: model.StatusQueued})
	if _, err := db.Exec(`UPDATE runs SET requires_os='darwin' WHERE id=?`, run4.ID); err != nil {
		t.Fatal(err)
	}
	if r := lease("w1"); r == nil || r.ID != run4.ID {
		t.Fatalf("darwin run with only a linux peer idle: %v", r)
	}
}
