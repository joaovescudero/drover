//go:build unix

package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/workspace"
)

func shortAgentGrace(t *testing.T) {
	old := agentGrace
	agentGrace = 500 * time.Millisecond
	t.Cleanup(func() { agentGrace = old })
}

func assertPidDead(t *testing.T, pidFile string) {
	t.Helper()
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("process %d still alive", pid)
		}
	}
}

func TestCommandAgentTimeoutKillsTree(t *testing.T) {
	shortAgentGrace(t)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	env := (&workspace.Env{}).Clone().Set("PATH", os.Getenv("PATH"))
	c := &Command{cfg: config.AIConfig{Command: []string{"bash", "-c", "sleep 30 & echo $! > " + pidFile + "; sleep 30"},
		Timeout: config.Duration(time.Second)}, env: env, redact: func(s string) string { return s }}
	start := time.Now()
	_, err := c.Run(context.Background(), Request{Prompt: "hi", Dir: dir}, nil)
	if !errors.Is(err, ErrTimeout) || err.Error() != "agent timed out after 1s" {
		t.Fatalf("err = %v", err)
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Fatalf("Run took %s", d)
	}
	assertPidDead(t, pidFile)
}

func TestClaudeCodeTimeoutKillsTree(t *testing.T) {
	shortAgentGrace(t)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	bin := filepath.Join(dir, "claude")
	script := "#!/bin/sh\nsleep 30 & echo $! > '" + pidFile + "'\nsleep 30\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	env := (&workspace.Env{}).Clone().Set("PATH", os.Getenv("PATH"))
	c := &ClaudeCode{cfg: config.AIConfig{Binary: bin}, env: env, redact: func(s string) string { return s }}
	start := time.Now()
	_, err := c.Run(context.Background(), Request{Prompt: "hi", Dir: dir, Timeout: time.Second}, nil)
	if !errors.Is(err, ErrTimeout) || err.Error() != "agent timed out after 1s" {
		t.Fatalf("err = %v", err)
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Fatalf("Run took %s", d)
	}
	assertPidDead(t, pidFile)
}
