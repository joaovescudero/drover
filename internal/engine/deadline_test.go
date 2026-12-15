package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/protocol"
)

// The deadline stopped an agent that had ended its turn waiting on background
// work: its kept result is a progress note, not JSON. The step fails as a
// timeout instead of asking the agent to resend the JSON, which only got a
// blocked answer that hid the timeout (initech #2186/#2187).
func TestAgentKeptAtDeadlineWithoutJSONIsTimeout(t *testing.T) {
	const flow = `
steps:
  - {id: prepare, type: workspace.prepare}
  - id: implement
    type: agent
    with: {prompt: "do it", output: json}
`
	ag := &fakeAgent{kept: true}
	ag.act = func(dir, prompt string) string {
		return "The iOS build is running on NoMac; I'll report when it finishes."
	}
	e, rep, _ := setup(t, flow, nil, &fakeVCS{origin: newOrigin(t)}, ag)
	status, _ := e.Execute(context.Background())
	if status != protocol.StatusFailed {
		t.Fatalf("status = %s\n%s", status, strings.Join(rep.events, "\n"))
	}
	if len(ag.calls) != 1 {
		t.Errorf("calls = %q, want no resend", ag.calls)
	}
	log := strings.Join(rep.events, "\n")
	if !strings.Contains(log, "agent timed out: the agent was still waiting on background work; last message: The iOS build is running") {
		t.Errorf("events:\n%s", log)
	}
}

// A kept result that is the agent's JSON answer still stands.
func TestAgentKeptAtDeadlineWithJSONStands(t *testing.T) {
	const flow = `
steps:
  - {id: prepare, type: workspace.prepare}
  - id: implement
    type: agent
    with: {prompt: "do it", output: json}
  - {id: done, type: log, with: {message: "v={{.Steps.implement.v}}"}, next: end}
`
	ag := &fakeAgent{kept: true}
	ag.act = func(dir, prompt string) string { return `{"v": "ok"}` }
	e, rep, _ := setup(t, flow, nil, &fakeVCS{origin: newOrigin(t)}, ag)
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
}
