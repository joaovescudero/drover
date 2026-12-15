package engine

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/protocol"
)

type queuedAgent struct {
	fakeAgent
	queue time.Duration
}

func (a *queuedAgent) Run(ctx context.Context, r agent.Request, on func(agent.Event)) (*agent.Result, error) {
	select {
	case <-time.After(a.queue):
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for a free agent slot: %w", ctx.Err())
	}
	return a.fakeAgent.Run(ctx, r, on)
}

const agentTimeoutFlow = `
steps:
  - {id: prepare, type: workspace.prepare}
  - {id: refine, type: agent, timeout: 50ms, with: {prompt: "refine {{.Task.Key}}"}}
`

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

type slowTracker struct{ fakeTracker }

func (t *slowTracker) Transition(ctx context.Context, k, to string) error {
	<-ctx.Done()
	return ctx.Err()
}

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
