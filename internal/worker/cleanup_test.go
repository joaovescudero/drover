package worker

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/workspace"
)

type cleanupCase struct {
	w      *Worker
	rs     *resultServer
	log    *logBuf
	layout workspace.Layout
	// seenAtUpdate records whether the run dir existed when the terminal
	// status reached the server.
	seenAtUpdate []bool
}

func newCleanupCase(t *testing.T) *cleanupCase {
	c := &cleanupCase{}
	c.rs = newResultServer(t, "/api/worker/runs/r1/update")
	c.w, c.log = newResultWorker(t, c.rs.srv.URL)
	c.w.active = map[string]context.CancelFunc{}
	c.w.reps = map[string]*reporter{}
	c.layout = workspace.NewLayout(c.w.cfg.DataDir, "p")
	c.rs.onResult = func() {
		_, err := os.Stat(c.layout.Run("r1"))
		c.seenAtUpdate = append(c.seenAtUpdate, err == nil)
	}
	for _, f := range []string{
		filepath.Join(c.layout.Run("r1"), "app", "a.txt"),
		filepath.Join(c.layout.Run("r1"), "extra", "b.txt"),
		filepath.Join(c.layout.Attachments("r1"), "img.png"),
		filepath.Join(c.layout.Run("r2"), "app", "a.txt"),
		filepath.Join(c.layout.Attachments("r2"), "img.png"),
		filepath.Join(c.layout.Workspaces(), "autopilot-app", "a.txt"),
	} {
		os.MkdirAll(filepath.Dir(f), 0o755)
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

// run executes startRun with a fake execution and waits until it is done
// (and the trash removed).
func (c *cleanupCase) run(t *testing.T, ctx context.Context, status string, err error) {
	t.Helper()
	c.w.runExec = func(context.Context, *protocol.Run, json.RawMessage, *reporter) (string, error) { return status, err }
	c.w.startRun(ctx, protocol.LeaseResponse{Run: &protocol.Run{ID: "r1", Project: "p"}})
	deadline := time.Now().Add(5 * time.Second)
	for {
		c.w.mu.Lock()
		n := len(c.w.active)
		c.w.mu.Unlock()
		ents, _ := os.ReadDir(c.layout.Workspaces())
		trash := false
		for _, e := range ents {
			trash = trash || strings.HasPrefix(e.Name(), ".trash-")
		}
		if n == 0 && !trash {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("run did not finish (active=%d trash=%v)", n, trash)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (c *cleanupCase) has(rel ...string) bool {
	_, err := os.Stat(filepath.Join(append([]string{c.layout.Root}, rel...)...))
	return err == nil
}

func (c *cleanupCase) othersIntact(t *testing.T) {
	t.Helper()
	if !c.has("workspaces", "r2", "app", "a.txt") || !c.has("attachments", "r2", "img.png") || !c.has("workspaces", "autopilot-app", "a.txt") {
		t.Fatal("another run's dir or the autopilot checkout was touched")
	}
}

func (c *cleanupCase) kept(t *testing.T) {
	t.Helper()
	if !c.has("workspaces", "r1", "app", "a.txt") || !c.has("workspaces", "r1", "extra", "b.txt") || !c.has("attachments", "r1", "img.png") {
		t.Fatal("run workspace or attachments removed")
	}
	c.othersIntact(t)
}

func (c *cleanupCase) sentStatus(t *testing.T) string {
	t.Helper()
	c.rs.mu.Lock()
	defer c.rs.mu.Unlock()
	if len(c.rs.bodies) == 0 {
		return ""
	}
	var u protocol.RunUpdate
	json.Unmarshal(c.rs.bodies[len(c.rs.bodies)-1], &u)
	return u.Status
}

// TestCleanupFinishedRun: succeeded and cancelled runs lose their workspace
// (all repos) and attachments before the terminal status is reported.
func TestCleanupFinishedRun(t *testing.T) {
	for _, status := range []string{protocol.StatusSucceeded, protocol.StatusCancelled} {
		t.Run(status, func(t *testing.T) {
			c := newCleanupCase(t)
			c.run(t, context.Background(), status, nil)
			if got := c.sentStatus(t); got != status {
				t.Fatalf("status sent = %q", got)
			}
			if c.has("workspaces", "r1") || c.has("attachments", "r1") {
				t.Fatal("run workspace or attachments left")
			}
			c.rs.mu.Lock()
			seen := c.seenAtUpdate
			c.rs.mu.Unlock()
			if len(seen) != 1 || seen[0] {
				t.Fatalf("run dir present when the terminal status arrived: %v", seen)
			}
			c.othersIntact(t)
		})
	}
}

func TestCleanupKeepsWorkspace(t *testing.T) {
	t.Run("failed", func(t *testing.T) {
		c := newCleanupCase(t)
		c.run(t, context.Background(), protocol.StatusFailed, context.DeadlineExceeded)
		if got := c.sentStatus(t); got != protocol.StatusFailed {
			t.Fatalf("status sent = %q", got)
		}
		c.kept(t)
	})
	t.Run("disabled", func(t *testing.T) {
		c := newCleanupCase(t)
		off := false
		c.w.cfg.CleanupWorkspaces = &off
		c.run(t, context.Background(), protocol.StatusSucceeded, nil)
		if got := c.sentStatus(t); got != protocol.StatusSucceeded {
			t.Fatalf("status sent = %q", got)
		}
		c.kept(t)
	})
	t.Run("shutdown", func(t *testing.T) {
		c := newCleanupCase(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		c.run(t, ctx, protocol.StatusCancelled, context.Canceled)
		c.kept(t)
	})
	t.Run("requeued os", func(t *testing.T) {
		c := newCleanupCase(t)
		c.run(t, context.Background(), protocol.StatusFailed, errRequeuedOS)
		c.kept(t)
	})
	t.Run("busy", func(t *testing.T) {
		c := newCleanupCase(t)
		c.w.active["r1"] = func() {}
		c.w.runExec = func(context.Context, *protocol.Run, json.RawMessage, *reporter) (string, error) {
			t.Error("executed twice")
			return protocol.StatusSucceeded, nil
		}
		c.w.startRun(context.Background(), protocol.LeaseResponse{Run: &protocol.Run{ID: "r1", Project: "p"}})
		c.kept(t)
		if c.sentStatus(t) != "" {
			t.Fatal("status sent")
		}
	})
}

// TestCleanupErrorIsOnlyLogged: a removal that fails leaves a warn log and
// the reported status untouched.
func TestCleanupErrorIsOnlyLogged(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	c := newCleanupCase(t)
	ws := c.layout.Workspaces()
	att := filepath.Join(c.layout.Root, "attachments")
	os.Chmod(ws, 0o555)
	os.Chmod(att, 0o555)
	t.Cleanup(func() { os.Chmod(ws, 0o755); os.Chmod(att, 0o755) })
	c.run(t, context.Background(), protocol.StatusSucceeded, nil)
	if got := c.sentStatus(t); got != protocol.StatusSucceeded {
		t.Fatalf("status sent = %q", got)
	}
	l := c.log.String()
	if !strings.Contains(l, "level=WARN") || !strings.Contains(l, "could not remove run workspace") ||
		!strings.Contains(l, "could not remove run attachments") {
		t.Fatalf("log:\n%s", l)
	}
	// the rename failed: the checkout is intact (attachments may be partly gone)
	if !c.has("workspaces", "r1", "app", "a.txt") || !c.has("workspaces", "r1", "extra", "b.txt") {
		t.Fatal("run workspace changed")
	}
	c.othersIntact(t)
}

// TestPurgeTrashAtStart: trash left by a crash is removed for every project.
func TestPurgeTrashAtStart(t *testing.T) {
	c := newCleanupCase(t)
	ro := filepath.Join(c.layout.Workspaces(), ".trash-r0-1", "app", "ro")
	os.MkdirAll(ro, 0o755)
	os.WriteFile(filepath.Join(ro, "f"), []byte("x"), 0o444)
	os.Chmod(ro, 0o555)
	c.w.purgeTrash()
	if c.has("workspaces", ".trash-r0-1") {
		t.Fatal("trash left")
	}
	c.kept(t)
}
