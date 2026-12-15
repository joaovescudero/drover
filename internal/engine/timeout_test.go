package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/protocol"
)

// queuedAgent waits `queue` (like the worker waiting for a free agent slot)
// before running, honouring ctx like slotSem.acquire does.
type queuedAgent struct {
	fakeAgent
	queue time.Duration
	err   error
}

func (a *queuedAgent) Run(ctx context.Context, r agent.Request, on func(agent.Event)) (*agent.Result, error) {
	select {
	case <-time.After(a.queue):
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for a free agent slot: %w", ctx.Err())
	}
	if a.err != nil {
		return &agent.Result{}, a.err
	}
	return a.fakeAgent.Run(ctx, r, on)
}

const agentTimeoutFlow = `
steps:
  - {id: prepare, type: workspace.prepare}
  - {id: refine, type: agent, timeout: 50ms, with: {prompt: "refine {{.Task.Key}}"}}
`

// Reproduces #237: the agent slot was busy longer than the refine timeout and
// the step failed with a raw "context deadline exceeded", reported as an
// internal error. The wait for a slot must not consume the step timeout.
func TestAgentStepSlotWaitDoesNotConsumeTimeout(t *testing.T) {
	ag := &queuedAgent{fakeAgent: fakeAgent{act: func(dir, p string) string { return "ok" }}, queue: 200 * time.Millisecond}
	e, rep, _ := setup(t, agentTimeoutFlow, nil, &fakeVCS{origin: newOrigin(t)}, &ag.fakeAgent)
	e.Agent = ag
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if len(ag.reqs) != 1 || ag.reqs[0].Timeout != 50*time.Millisecond {
		t.Fatalf("reqs = %+v, want the step timeout per agent run", ag.reqs)
	}
}

// Cancelling the run while the step waits for a slot is still a cancellation.
func TestAgentStepSlotWaitCancelled(t *testing.T) {
	ag := &queuedAgent{fakeAgent: fakeAgent{act: func(dir, p string) string { return "ok" }}, queue: time.Hour}
	e, rep, _ := setup(t, agentTimeoutFlow, nil, &fakeVCS{origin: newOrigin(t)}, &ag.fakeAgent)
	e.Agent = ag
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	status, err := e.Execute(ctx)
	if status != protocol.StatusCancelled {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if IsStepFailure(err) {
		t.Fatalf("cancellation classified as step failure: %v", err)
	}
	if e.State.InStep != "refine" {
		t.Fatalf("InStep = %q, want refine kept for the resume", e.State.InStep)
	}
}

// An agent that runs past its timeout fails the work, not drover.
func TestAgentTimeoutStepFailureWithStepError(t *testing.T) {
	ag := &queuedAgent{fakeAgent: fakeAgent{act: func(dir, p string) string { return "ok" }},
		err: fmt.Errorf("%w after 50ms", agent.ErrTimeout)}
	e, rep, _ := setup(t, agentTimeoutFlow, nil, &fakeVCS{origin: newOrigin(t)}, &ag.fakeAgent)
	e.Agent = ag
	status, err := e.Execute(context.Background())
	if status != protocol.StatusFailed || !IsStepFailure(err) {
		t.Fatalf("status=%s err=%v (step failure=%v)\n%s", status, err, IsStepFailure(err), strings.Join(rep.events, "\n"))
	}
	var se *StepError
	if !errors.As(err, &se) || se.StepID != "refine" || se.StepType != "agent" {
		t.Fatalf("err = %#v", err)
	}
	if !strings.Contains(err.Error(), "agent timed out after 50ms") {
		t.Fatalf("msg = %q", err)
	}
}

// slowTracker blocks Transition until ctx is done and returns the raw ctx
// error, like any step code that does not wrap it.
type slowTracker struct{ fakeTracker }

func (t *slowTracker) Transition(ctx context.Context, k, to string) error {
	<-ctx.Done()
	return ctx.Err()
}

// Any step whose timeout expires with an untyped error ends as a step
// failure with a clear message, never a raw "context deadline exceeded".
func TestStepTimeoutBecomesStepFailure(t *testing.T) {
	const flow = `
steps:
  - {id: start, type: tracker.transition, timeout: 50ms, retries: 2, with: {to: in_progress}}
`
	e, rep, _ := setup(t, flow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	e.Tracker = &slowTracker{}
	status, err := e.Execute(context.Background())
	if status != protocol.StatusFailed || !IsStepFailure(err) {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if want := "step start timed out after 50ms: context deadline exceeded"; !strings.Contains(err.Error(), want) {
		t.Fatalf("msg = %q, want %q", err, want)
	}
	for _, ev := range rep.events {
		if strings.Contains(ev, "retrying") {
			t.Fatalf("timeout retried: %s", ev)
		}
	}
}
