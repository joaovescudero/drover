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

func waitPending(t *testing.T, cmd *exec.Cmd, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		if _, ok := pending.Load(cmd); ok {
			return
		}
		if time.Now().After(deadline) {
			_ = kill(cmd)
			t.Fatalf("cmd never registered in pending")
		}
		time.Sleep(10 * time.Millisecond)
	}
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
	waitPending(t, cmd, 5*time.Second)
	if err := syscall.Kill(pid, 0); err != nil {
		_ = kill(cmd)
		t.Fatalf("child died on SIGTERM: %v", err)
	}
	KillPending()
	if _, ok := pending.Load(cmd); ok {
		_ = kill(cmd)
		t.Fatal("cmd still pending after KillPending")
	}
	waitDead(t, pid, 3*time.Second)
	<-done
}
