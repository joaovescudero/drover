// Package hoststats samples a worker host's CPU, memory, disk and battery
// for the dashboard's Workers page. It uses only the standard library and
// the OS's own tools (top, vm_stat, pmset on macOS; /proc and /sys on
// Linux); anything it cannot read is left empty, never guessed.
package hoststats

import (
	"context"
	"os/exec"
	"runtime"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

// Sampler keeps the latest reading, refreshed in the background by Run.
type Sampler struct {
	DiskPath string // filesystem to measure (the worker's data dir)

	mu     sync.Mutex
	latest *protocol.HostStats
	cpu    cpuState
}

// Run samples every interval until ctx is cancelled. The first reading is
// taken immediately.
func (s *Sampler) Run(ctx context.Context, every time.Duration) {
	for {
		st := s.Sample(ctx)
		s.mu.Lock()
		s.latest = st
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// Latest returns a copy of the latest reading (nil before the first).
func (s *Sampler) Latest() *protocol.HostStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.latest == nil {
		return nil
	}
	c := *s.latest
	if c.Battery != nil {
		b := *c.Battery
		c.Battery = &b
	}
	return &c
}

// Sample takes one reading now.
func (s *Sampler) Sample(ctx context.Context) *protocol.HostStats {
	st := &protocol.HostStats{At: time.Now().UTC(), OS: runtime.GOOS, Arch: runtime.GOARCH, Cores: runtime.NumCPU()}
	if s.DiskPath != "" {
		st.DiskPath = s.DiskPath
		st.DiskUsed, st.DiskTotal = disk(s.DiskPath)
	}
	readHost(ctx, st, &s.cpu)
	return st
}

// run runs a tool with a short timeout and returns its stdout ("" on error).
func run(ctx context.Context, name string, args ...string) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		return ""
	}
	return string(out)
}

func pct(v float64) *float64 {
	if v < 0 {
		v = 0
	}
	if v > 100 {
		v = 100
	}
	return &v
}
