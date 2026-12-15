package worker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/agent"
)

type nopSink struct{}

func (nopSink) Event(step, kind, msg string) {}

type nopRunner struct{ runs int }

func (r *nopRunner) Run(ctx context.Context, req agent.Request, on func(agent.Event)) (*agent.Result, error) {
	r.runs++
	return &agent.Result{Output: "ok"}, nil
}

// With every slot busy, a deadline hit while waiting says so.
func TestSlotRunnerWaitError(t *testing.T) {
	slots := newSlotSem(1)
	if !slots.tryAcquire() {
		t.Fatal("slot")
	}
	inner := &nopRunner{}
	s := &slotRunner{Runner: inner, slots: slots, rep: nopSink{}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := s.Run(ctx, agent.Request{}, nil)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.HasPrefix(err.Error(), "waiting for a free agent slot: ") {
		t.Fatalf("err = %v", err)
	}
	if inner.runs != 0 || slots.busy() != 1 {
		t.Fatalf("runs=%d busy=%d", inner.runs, slots.busy())
	}
}
