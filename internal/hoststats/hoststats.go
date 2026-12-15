package hoststats

import (
	"context"
	"os/exec"
	"runtime"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

type Sampler struct {
	DiskPath string

	mu     sync.Mutex
	latest *protocol.HostStats
	cpu    cpuState
}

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

func (s *Sampler) Sample(ctx context.Context) *protocol.HostStats {
	st := &protocol.HostStats{At: time.Now().UTC(), OS: runtime.GOOS, Arch: runtime.GOARCH, Cores: runtime.NumCPU()}
	if s.DiskPath != "" {
		st.DiskPath = s.DiskPath
		st.DiskUsed, st.DiskTotal = disk(s.DiskPath)
	}
	readHost(ctx, st, &s.cpu)
	return st
}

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
