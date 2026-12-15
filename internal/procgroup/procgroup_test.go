//go:build unix

package procgroup

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// waitDead polls until pid no longer exists.
func waitDead(t *testing.T, pid int, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("process %d still alive", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func readPid(t *testing.T, path string) int {
	t.Helper()
	for i := 0; i < 100; i++ {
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

func TestConfigureKillsTermIgnoringGrandchild(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	script := `bash -c 'trap "" TERM; echo $$ > "$PIDFILE"; sleep 30' & sleep 30`
	cmd := exec.CommandContext(ctx, "bash", "-c", script)
	cmd.Env = append(os.Environ(), "PIDFILE="+pidFile)
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	grace := 300 * time.Millisecond
	Configure(cmd, grace)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := readPid(t, pidFile)
	start := time.Now()
	cancel()
	err := cmd.Wait()
	if err == nil {
		t.Fatal("expected an error after cancel")
	}
	if d := time.Since(start); d > grace+2*time.Second {
		t.Fatalf("Wait took %s", d)
	}
	waitDead(t, pid, grace+2*time.Second)
}

// TestKillPendingSkipsGrace: a group that ignores SIGTERM dies at once on
// KillPending instead of after its grace period (used before exec(2)).
func TestKillPendingSkipsGrace(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-c", `trap "" TERM; echo $$ > "$PIDFILE"; while :; do sleep 0.1; done`)
	cmd.Env = append(os.Environ(), "PIDFILE="+pidFile)
	Configure(cmd, time.Minute)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := readPid(t, pidFile)
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	cancel()
	time.Sleep(200 * time.Millisecond) // SIGTERM sent and ignored
	KillPending()
	waitDead(t, pid, 3*time.Second)
	<-done
}
