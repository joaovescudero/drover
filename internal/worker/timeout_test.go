package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/engine"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

type nopSink struct{}

func (nopSink) Event(step, kind, msg string) {}

type nopRunner struct{ runs int }

func (r *nopRunner) Run(ctx context.Context, req agent.Request, on func(agent.Event)) (*agent.Result, error) {
	r.runs++
	return &agent.Result{Output: "ok"}, nil
}

// #237: with every slot busy, a deadline hit while waiting says so.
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

type timeoutRunner struct{}

func (timeoutRunner) Run(ctx context.Context, req agent.Request, on func(agent.Event)) (*agent.Result, error) {
	return &agent.Result{}, fmt.Errorf("%w after %s", agent.ErrTimeout, req.Timeout)
}

// An agent timeout is a failure of the task, not an drover bug (#237).
func TestClassifyAgentTimeout(t *testing.T) {
	b, err := config.BundleFromFiles(map[string]string{
		"project.yaml":  "id: demo\ntracker: {type: none}\nrepos:\n  - {name: app, type: github, owner: o, repo: r, token: secret:T}\n",
		"workflow.yaml": "steps:\n  - {id: refine, type: agent, timeout: 30m, with: {prompt: \"refine\"}}\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	st := engine.NewState(model.Task{Key: "DEMO-1"}, "")
	st.Dir = t.TempDir()
	e := &engine.Engine{RunID: "r1", Bundle: b, Project: &b.Project, Workflow: b.WorkflowFor(""),
		State: st, Agent: timeoutRunner{}, Reporter: nopReporter{}}
	status, err := e.Execute(context.Background())
	if status != protocol.StatusFailed || !strings.Contains(fmt.Sprint(err), "step refine: agent timed out after 30m0s") {
		t.Fatalf("status=%s err=%v", status, err)
	}
	if fi := classify(status, err); fi != (failureInfo{protocol.FailureTask, "refine", "agent"}) {
		t.Fatalf("classify = %+v", fi)
	}
}
