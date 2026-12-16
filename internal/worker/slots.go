package worker

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/workspace"
)

func (w *Worker) newAgent(p *config.Project, layout workspace.Layout, env *workspace.Env, sec *secrets.Resolver, extras agent.Extras, sink eventSink, onUsage func(*model.Usage)) (agent.Runner, error) {
	r, err := agent.New(p, layout, env, sec, extras)
	if err != nil {
		return nil, err
	}
	return w.inSlots(p.ID, r, sink, onUsage), nil
}

func (w *Worker) agentFor(b *config.Bundle) (agent.Runner, string, error) {
	sec, layout, env, err := w.projectDeps(b)
	if err != nil {
		return nil, "", err
	}
	r, err := agent.New(&b.Project, layout, env, sec, w.hostExtras())
	if err != nil {
		return nil, "", err
	}
	return r, layout.Tmp(), nil
}

func (w *Worker) inSlots(project string, r agent.Runner, sink eventSink, onUsage func(*model.Usage)) agent.Runner {
	note := w.noteUsage(project)
	return &slotRunner{Runner: r, slots: w.slots, rep: sink, onUsage: func(u *model.Usage) {
		note(u)
		if onUsage != nil {
			onUsage(u)
		}
	}}
}

func (w *Worker) askAgent(ctx context.Context, b *config.Bundle, log *slog.Logger, prompt string, timeout time.Duration) (*agent.Result, error) {
	build := w.QuickAgent
	if build == nil {
		build = w.agentFor
	}
	r, dir, err := build(b)
	if err != nil {
		return nil, err
	}
	actx, cancel := context.WithTimeout(ctx, timeout*3/2)
	defer cancel()
	return w.inSlots(b.Project.ID, r, logSink{log}, nil).Run(actx, agent.Request{Prompt: prompt, Dir: dir, Model: agent.QuickModel(b.Project.AI), Timeout: timeout}, nil)
}

type eventSink interface {
	Event(step, kind, msg string)
}

type logSink struct{ log *slog.Logger }

func (l logSink) Event(step, kind, msg string) {
	if kind == protocol.EventError || kind == protocol.EventWarn {
		l.log.Warn(msg, "step", step)
		return
	}
	l.log.Debug(msg, "step", step, "kind", kind)
}

type slotWaiter interface {
	SlotWait(on bool)
}

const slotWaitMessage = "waiting for a free agent slot on this host"

type slotRunner struct {
	agent.Runner
	slots   *slotSem
	rep     eventSink
	onUsage func(*model.Usage)
}

func (s *slotRunner) Run(ctx context.Context, req agent.Request, on func(agent.Event)) (*agent.Result, error) {
	if s.onUsage != nil {
		inner := on
		on = func(ev agent.Event) {
			if ev.Kind == agent.EventUsage && ev.Usage != nil {
				s.onUsage(ev.Usage)
			}
			if inner != nil {
				inner(ev)
			}
		}
	}
	if !s.slots.tryAcquire() {
		s.rep.Event("", protocol.EventInfo, slotWaitMessage)
		if err := s.waitSlot(ctx); err != nil {
			return nil, fmt.Errorf("waiting for a free agent slot: %w", err)
		}
	}
	defer s.slots.release()
	return s.Runner.Run(ctx, req, on)
}

func (s *slotRunner) waitSlot(ctx context.Context) error {
	sw, ok := s.rep.(slotWaiter)
	if !ok {
		return s.slots.acquire(ctx)
	}
	shown := make(chan struct{})
	go func() {
		defer close(shown)
		sw.SlotWait(true)
	}()
	err := s.slots.acquire(ctx)
	<-shown
	sw.SlotWait(false)
	return err
}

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
