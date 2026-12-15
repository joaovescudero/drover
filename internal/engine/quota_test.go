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

// quotaAgent fails the first `fail` calls with a QuotaError resetting in
// `reset`, then behaves like the wrapped fake agent.
type quotaAgent struct {
	fakeAgent
	fail  int
	reset time.Duration
	runs  int
}

func (a *quotaAgent) Run(ctx context.Context, r agent.Request, on func(agent.Event)) (*agent.Result, error) {
	a.runs++
	if a.runs <= a.fail {
		return &agent.Result{}, &agent.QuotaError{Window: "five_hour", ResetsAt: time.Now().Add(a.reset),
			Message: "You've hit your 5-hour limit · resets 1:50pm (America/Sao_Paulo)"}
	}
	return a.fakeAgent.Run(ctx, r, on)
}

func shortQuota(t *testing.T) {
	m, d, x, h, p := quotaMargin, quotaDefaultWait, quotaMaxWait, quotaMaxHits, quotaPoll
	quotaMargin, quotaDefaultWait, quotaMaxWait, quotaMaxHits, quotaPoll = 10*time.Millisecond, 10*time.Millisecond, time.Second, 3, 5*time.Millisecond
	t.Cleanup(func() { quotaMargin, quotaDefaultWait, quotaMaxWait, quotaMaxHits, quotaPoll = m, d, x, h, p })
}

const quotaFlow = `
steps:
  - {id: prepare, type: workspace.prepare}
  - {id: refine, type: agent, with: {prompt: "refine {{.Task.Key}}"}}
`

func quotaEngine(t *testing.T, fail int, reset time.Duration) (*Engine, *memReporter, *quotaAgent) {
	ag := &quotaAgent{fakeAgent: fakeAgent{act: func(dir, p string) string { return "ok" }}, fail: fail, reset: reset}
	e, rep, _ := setup(t, quotaFlow, nil, &fakeVCS{origin: newOrigin(t)}, nil)
	e.Agent = ag
	return e, rep, ag
}

// TestQuotaWaitsAndRetries is a regression test: the agent hits the 5-hour limit;
// the step waits for the reset (waiting_for=quota) and runs again without
// consuming retries (the step has none).
func TestQuotaWaitsAndRetries(t *testing.T) {
	shortQuota(t)
	e, rep, ag := quotaEngine(t, 2, 20*time.Millisecond)
	status, err := e.Execute(context.Background())
	if status != protocol.StatusSucceeded || err != nil || ag.runs != 3 {
		t.Fatalf("status=%s err=%v runs=%d\n%s", status, err, ag.runs, strings.Join(rep.snapshot(), "\n"))
	}
	waits := 0
	for _, u := range rep.updates {
		if u.WaitingFor == "quota" {
			waits++
			if u.CurrentStep != "refine" || !strings.Contains(u.Message, "waiting for reset") {
				t.Errorf("update=%+v", u)
			}
		}
	}
	if waits != 2 || !strings.Contains(strings.Join(rep.snapshot(), "\n"), "warn Claude quota exhausted") {
		t.Fatalf("waits=%d\n%s", waits, strings.Join(rep.snapshot(), "\n"))
	}
}

func TestQuotaBeyondMaxWaitFails(t *testing.T) {
	shortQuota(t)
	e, rep, ag := quotaEngine(t, 1, time.Hour)
	status, err := e.Execute(context.Background())
	if status != protocol.StatusFailed || !IsStepFailure(err) || !strings.Contains(err.Error(), "exceeds the maximum wait") || ag.runs != 1 {
		t.Fatalf("status=%s err=%v runs=%d\n%s", status, err, ag.runs, strings.Join(rep.snapshot(), "\n"))
	}
}

func TestQuotaTooManyHitsFails(t *testing.T) {
	shortQuota(t)
	e, _, ag := quotaEngine(t, 10, 0)
	status, err := e.Execute(context.Background())
	if status != protocol.StatusFailed || !IsStepFailure(err) || ag.runs != quotaMaxHits+1 {
		t.Fatalf("status=%s err=%v runs=%d", status, err, ag.runs)
	}
}

func TestQuotaWaitCancelled(t *testing.T) {
	shortQuota(t)
	quotaMaxWait = time.Hour
	e, rep, ag := quotaEngine(t, 1, 30*time.Minute)
	rep.hook = func(u protocol.RunUpdate) {
		if u.WaitingFor == "quota" {
			rep.control.Cancelled = true // called under rep.mu
		}
	}
	done := make(chan struct{})
	var status string
	var err error
	go func() { status, err = e.Execute(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not interrupt the quota wait")
	}
	if status != protocol.StatusCancelled || err != ErrCancelled || ag.runs != 1 {
		t.Fatalf("status=%s err=%v runs=%d", status, err, ag.runs)
	}
}

const gateFlow = `
steps:
  - {id: prepare, type: workspace.prepare}
  - {id: note, type: log, with: {message: "not an agent step"}}
  - {id: refine, type: agent, with: {prompt: "refine {{.Task.Key}}"}}
`

// TestQuotaGateHoldsAgentStep: with the subscription over an ai.quota cap,
// non-agent steps run and the agent step waits (waiting_for=quota) without
// the 8h limit nor the hit count, then continues on its own.
func TestQuotaGateHoldsAgentStep(t *testing.T) {
	shortQuota(t)
	quotaMaxWait, quotaMaxHits = time.Millisecond, 0 // must not apply to the gate
	ag := &quotaAgent{fakeAgent: fakeAgent{act: func(dir, p string) string { return "ok" }}}
	e, rep, _ := setup(t, gateFlow, nil, &fakeVCS{origin: newOrigin(t)}, nil)
	e.Agent = ag
	checks := 0
	const msg = "configured 7-day quota (70%) reached: 72% used, resumes at 2026-12-12 12:00 UTC"
	e.QuotaGate = func() (bool, string) {
		checks++
		return checks <= 5, msg
	}
	status, err := e.Execute(context.Background())
	if status != protocol.StatusSucceeded || err != nil || ag.runs != 1 || checks != 6 {
		t.Fatalf("status=%s err=%v runs=%d checks=%d\n%s", status, err, ag.runs, checks, strings.Join(rep.snapshot(), "\n"))
	}
	waits := 0
	for _, u := range rep.updates {
		if u.WaitingFor == "quota" {
			waits++
			if u.CurrentStep != "refine" || u.Message != msg || u.Status != protocol.StatusRunning {
				t.Errorf("update=%+v", u)
			}
		}
	}
	log := strings.Join(rep.snapshot(), "\n")
	if waits != 1 || !strings.Contains(log, "not an agent step") {
		t.Fatalf("waits=%d\n%s", waits, log)
	}
}

func TestQuotaGateCancelled(t *testing.T) {
	shortQuota(t)
	ag := &quotaAgent{fakeAgent: fakeAgent{act: func(dir, p string) string { return "ok" }}}
	e, rep, _ := setup(t, gateFlow, nil, &fakeVCS{origin: newOrigin(t)}, nil)
	e.Agent = ag
	e.QuotaGate = func() (bool, string) { return true, "configured 5-hour quota (90%) reached" }
	rep.hook = func(u protocol.RunUpdate) {
		if u.WaitingFor == "quota" {
			rep.control.Cancelled = true
		}
	}
	done := make(chan struct{})
	var status string
	var err error
	go func() { status, err = e.Execute(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not interrupt the quota gate")
	}
	if status != protocol.StatusCancelled || err != ErrCancelled || ag.runs != 0 {
		t.Fatalf("status=%s err=%v runs=%d", status, err, ag.runs)
	}
}

// timeoutAgent always runs past the step's timeout, like the claude runner.
type timeoutAgent struct{ runs int }

func (a *timeoutAgent) Run(ctx context.Context, r agent.Request, on func(agent.Event)) (*agent.Result, error) {
	a.runs++
	return &agent.Result{Output: "partial", SessionID: "s1", Duration: "1s"}, fmt.Errorf("%w after 1s", agent.ErrTimeout)
}

// TestAgentTimeoutIsStepFailure is a regression test: an agent that times out
// fails the work (no internal error report) and is not re-run by retries.
func TestAgentTimeoutIsStepFailure(t *testing.T) {
	flow := `
steps:
  - {id: prepare, type: workspace.prepare}
  - {id: implement, type: agent, retries: 2, with: {prompt: "implement {{.Task.Key}}"}}
`
	e, _, _ := setup(t, flow, nil, &fakeVCS{origin: newOrigin(t)}, nil)
	ag := &timeoutAgent{}
	e.Agent = ag
	status, err := e.Execute(context.Background())
	var se *StepError
	if status != protocol.StatusFailed || !IsStepFailure(err) || !errors.As(err, &se) || se.StepID != "implement" || se.StepType != "agent" {
		t.Fatalf("status=%s err=%#v", status, err)
	}
	if err.Error() != "step implement: agent timed out after 1s" || ag.runs != 1 {
		t.Fatalf("err=%q runs=%d", err, ag.runs)
	}
	if out := e.State.Steps["implement"]; out["session_id"] != "s1" || out["output"] != "partial" {
		t.Fatalf("partial output lost: %v", out)
	}
}
