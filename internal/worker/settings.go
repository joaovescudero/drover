package worker

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"sync"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/protocol"
)

// slotSem bounds concurrently executing agents. Unlike a buffered channel
// its limit can change at runtime (server settings): lowering it lets busy
// agents finish and holds new ones until the count drops below the limit.
type slotSem struct {
	mu          sync.Mutex
	used, limit int
	wake        chan struct{}
}

func newSlotSem(limit int) *slotSem { return &slotSem{limit: max(limit, 1), wake: make(chan struct{})} }

func (s *slotSem) tryAcquire() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.used < s.limit {
		s.used++
		return true
	}
	return false
}

func (s *slotSem) acquire(ctx context.Context) error {
	for {
		s.mu.Lock()
		if s.used < s.limit {
			s.used++
			s.mu.Unlock()
			return nil
		}
		ch := s.wake
		s.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// broadcast wakes every waiter; callers hold s.mu.
func (s *slotSem) broadcast() {
	close(s.wake)
	s.wake = make(chan struct{})
}

func (s *slotSem) release() {
	s.mu.Lock()
	s.used--
	s.broadcast()
	s.mu.Unlock()
}

func (s *slotSem) setLimit(n int) {
	s.mu.Lock()
	if n = max(n, 1); n != s.limit {
		s.limit = n
		s.broadcast()
	}
	s.mu.Unlock()
}

func (s *slotSem) busy() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used
}

// capacity is how many runs this host holds at once (settings > worker.yaml).
func (w *Worker) capacity() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	if c := w.settings.Capacity; c != nil {
		return *c
	}
	return w.cfg.Capacity
}

// projectFilter is the projects this host is willing to serve (empty = all).
func (w *Worker) projectFilter() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if p := w.settings.Projects; p != nil {
		return slices.Clone(*p)
	}
	return slices.Clone(w.cfg.Projects)
}

func (w *Worker) wantsKeepAwake() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if k := w.settings.KeepAwake; k != nil {
		return *k
	}
	return w.cfg.KeepAwake == nil || *w.cfg.KeepAwake
}

func (w *Worker) agentSlots() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	if a := w.settings.AgentSlots; a != nil {
		return *a
	}
	return w.cfg.AgentSlots
}

// applySettings takes the server's overrides (nil: none) from a heartbeat.
func (w *Worker) applySettings(ws *protocol.WorkerSettings) {
	if ws == nil {
		ws = &protocol.WorkerSettings{}
	}
	w.mu.Lock()
	changed := w.settings.Version != ws.Version
	w.settings = *ws
	w.mu.Unlock()
	if changed {
		w.slots.setLimit(w.agentSlots())
		w.log.Info("worker settings applied", "version", ws.Version, "capacity", w.capacity(), "agent_slots", w.agentSlots())
	}
}

// baseConfig is worker.yaml alone; effectiveConfig adds the server settings.
func (w *Worker) baseConfig() *protocol.WorkerConfig {
	return &protocol.WorkerConfig{Capacity: w.cfg.Capacity, AgentSlots: w.cfg.AgentSlots,
		KeepAwake: w.cfg.KeepAwake == nil || *w.cfg.KeepAwake, AutoUpdate: w.cfg.AutoUpdate == nil || *w.cfg.AutoUpdate,
		Projects: nonNil(slices.Clone(w.cfg.Projects))}
}

func (w *Worker) effectiveConfig() *protocol.WorkerConfig {
	c := &protocol.WorkerConfig{Capacity: w.capacity(), AgentSlots: w.agentSlots(), KeepAwake: w.wantsKeepAwake(),
		AutoUpdate: w.wantsAutoUpdate(), Projects: nonNil(w.projectFilter())}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, s := range w.settings.Skills {
		if !s.Disabled {
			c.Skills = append(c.Skills, s.Name)
		}
	}
	c.MCPServers = slices.Sorted(maps.Keys(w.settings.MCPServers))
	c.SettingsVersion = w.settings.Version
	return c
}

// hostExtras are the skills and MCP servers this host adds to every run.
func (w *Worker) hostExtras() agent.Extras {
	w.mu.Lock()
	defer w.mu.Unlock()
	var e agent.Extras
	for _, s := range w.settings.Skills {
		if !s.Disabled {
			e.Skills = append(e.Skills, agent.Skill{Name: s.Name, Description: s.Description, Body: s.Body, Source: s.Source})
		}
	}
	e.SkillsCache = filepath.Join(w.cfg.DataDir, "host-skills-src")
	e.MCPServers = maps.Clone(w.settings.MCPServers)
	return e
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
