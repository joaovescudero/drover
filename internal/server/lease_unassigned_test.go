package server

import (
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

// Initech #2184/#2186: a retried run sticky to a worker that left the
// project's hosts (still online) is leased by a worker that serves it.
func TestLeaseYieldFreesRunsOfWorkerOutsideHosts(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "projects", "acme")
	writeFile(t, filepath.Join(dir, "project.yaml"), "id: acme\ntracker: {type: none}\nhosts: [w2]\nrepos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]\n")
	writeFile(t, filepath.Join(dir, "workflow.yaml"), "steps:\n  - {id: refine, type: log, with: {message: hi}}\n")
	t.Setenv("T_ADMIN_UA", strings.Repeat("a", 20))
	t.Setenv("T_W1_UA", strings.Repeat("b", 20))
	t.Setenv("T_W2_UA", strings.Repeat("c", 20))
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_ADMIN_UA", Workers: map[string]string{"w1": "osenv:T_W1_UA", "w2": "osenv:T_W2_UA"}}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.store.CreateRun("acme", "A-1", "t", "", "", protocol.StatusQueued, nil)
	if err != nil {
		t.Fatal(err)
	}
	// w1 ran it while it was still a host, then the run failed and was retried.
	if r, err := s.store.Lease("w1", "", []string{"acme"}, time.Minute, stickyFor, nil); err != nil || r == nil {
		t.Fatalf("w1 lease = %v %v", r, err)
	}
	if err := s.store.UpdateRun(run.ID, "w1", protocol.RunUpdate{Status: protocol.StatusFailed}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.RetryRun(run.ID, ""); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"w1", "w2"} {
		if err := s.store.Heartbeat(id, protocol.HeartbeatRequest{Hostname: id, Capacity: 10}); err != nil {
			t.Fatal(err)
		}
	}
	r, err := s.store.LeaseYielding("w2", "", []string{"acme"}, time.Minute, stickyFor, nil, s.leaseYield("w2"))
	if err != nil || r == nil || r.ID != run.ID {
		t.Fatalf("w2 lease = %+v %v", r, err)
	}
}
