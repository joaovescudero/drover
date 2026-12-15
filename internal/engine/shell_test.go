//go:build unix

package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

// readPid waits for a pid written by the step's script.
func readPid(t *testing.T, path string) int {
	t.Helper()
	for i := 0; i < 250; i++ {
		if b, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no pid in %s", path)
	return 0
}

// assertDead fails if pid is still alive after a short poll.
func assertDead(t *testing.T, pid int, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("process %d is still alive", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func shortGrace(t *testing.T, d time.Duration) {
	old := shellGrace
	shellGrace = d
	t.Cleanup(func() { shellGrace = old })
}

func shellWorkflow(timeout, run string) string {
	return fmt.Sprintf(`
steps:
  - {id: prepare, type: workspace.prepare}
  - id: sh
    type: shell
    timeout: %s
    with: {run: %q}
`, timeout, run)
}

func TestShellTimeoutKillsBackgroundChildren(t *testing.T) {
	shortGrace(t, 2*time.Second)
	pidFile := filepath.Join(t.TempDir(), "pid")
	run := "sleep 30 & echo $! > " + pidFile + "; sleep 30"
	e, _, _ := setup(t, shellWorkflow("1s", run), nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	start := time.Now()
	status, err := e.Execute(context.Background())
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("step took %s", d)
	}
	if status != protocol.StatusFailed || err == nil {
		t.Fatalf("status = %s, err = %v", status, err)
	}
	if out := fmt.Sprint(e.State.Steps["sh"]["output"]); !strings.Contains(out, "timed out after 1s") {
		t.Fatalf("output = %q", out)
	}
	assertDead(t, readPid(t, pidFile), time.Second)
}

func TestShellTimeoutKillsTermIgnoringChild(t *testing.T) {
	grace := 500 * time.Millisecond
	shortGrace(t, grace)
	pidFile := filepath.Join(t.TempDir(), "pid")
	run := `bash -c 'trap "" TERM; echo $$ > ` + pidFile + `; sleep 30' & sleep 30`
	e, _, _ := setup(t, shellWorkflow("1s", run), nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	start := time.Now()
	status, _ := e.Execute(context.Background())
	if d := time.Since(start); d > time.Second+grace+2*time.Second+time.Second { // + prepare
		t.Fatalf("step took %s", d)
	}
	if status != protocol.StatusFailed {
		t.Fatalf("status = %s", status)
	}
	assertDead(t, readPid(t, pidFile), time.Second)
}

func TestShellCancelKillsBackgroundChildren(t *testing.T) {
	grace := 500 * time.Millisecond
	shortGrace(t, grace)
	pidFile := filepath.Join(t.TempDir(), "pid")
	run := "sleep 30 & echo $! > " + pidFile + "; sleep 30"
	e, _, _ := setup(t, shellWorkflow("1m", run), nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		status string
		at     time.Time
	}
	done := make(chan result, 1)
	go func() {
		s, _ := e.Execute(ctx)
		done <- result{string(s), time.Now()}
	}()
	pid := readPid(t, pidFile)
	cancelled := time.Now()
	cancel()
	select {
	case r := <-done:
		if d := r.at.Sub(cancelled); d > grace+2*time.Second {
			t.Fatalf("returned %s after cancel", d)
		}
		if r.status != string(protocol.StatusCancelled) {
			t.Fatalf("status = %s", r.status)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Execute did not return after cancel")
	}
	assertDead(t, pid, time.Second)
}

func TestShellDetachedChildDoesNotFailStep(t *testing.T) {
	shortGrace(t, 300*time.Millisecond)
	pidFile := filepath.Join(t.TempDir(), "pid")
	// Exits 0 but leaves a child holding the output pipe.
	run := "sleep 5 & echo $! > " + pidFile + "; echo hi"
	e, _, _ := setup(t, shellWorkflow("1m", run), nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	start := time.Now()
	status, err := e.Execute(context.Background())
	syscall.Kill(readPid(t, pidFile), syscall.SIGKILL)
	if status != protocol.StatusSucceeded {
		t.Fatalf("status = %s, err = %v", status, err)
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Fatalf("took %s", d)
	}
	if out := fmt.Sprint(e.State.Steps["sh"]["output"]); !strings.Contains(out, "stopped waiting") {
		t.Fatalf("output = %q", out)
	}
}
