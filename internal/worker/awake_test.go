package worker

import (
	"io"
	"log/slog"
	"os/exec"
	"runtime"
	"strconv"
	"testing"
	"time"
)

func TestKeepAwakeStartsAndStopsCaffeinate(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("caffeinate is macOS only")
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var k keepAwake
	k.set(true, log)
	k.mu.Lock()
	cmd := k.cmd
	k.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		t.Fatal("caffeinate not started")
	}
	k.set(true, log) // idempotent
	if k.cmd != cmd {
		t.Fatal("started a second caffeinate")
	}
	k.set(false, log)
	time.Sleep(100 * time.Millisecond)
	if err := exec.Command("kill", "-0", itoa(cmd.Process.Pid)).Run(); err == nil {
		t.Fatal("caffeinate still running")
	}
}

func itoa(i int) string { return strconv.Itoa(i) }
