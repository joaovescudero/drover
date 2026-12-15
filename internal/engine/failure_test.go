package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/protocol"
)

// One fix step reached from two different failing steps sees which one
// failed and its output through {{.Failure}} (run 261207-6d7f54e97741: the
// fix prompt guessed from per-step outputs and showed the agent an empty error).
func TestFailureContextForSharedFixStep(t *testing.T) {
	const flow = `
steps:
  - {id: prepare, type: workspace.prepare}
  - id: first
    type: shell
    with: {run: "test -f a.txt || { echo first-boom; exit 1; }"}
    on_failure: fix
  - id: second
    type: shell
    with: {run: "test -f b.txt || { echo second-boom; exit 3; }"}
    on_failure: fix
  - {id: done, type: log, with: {message: "ok"}, next: end}
  - id: fix
    type: agent
    with: {prompt: "FIX step={{.Failure.Step}} err={{.Failure.Error}} out={{.Failure.Output}}"}
    next: first
`
	ag := &fakeAgent{}
	ag.act = func(dir, prompt string) string {
		switch {
		case strings.Contains(prompt, "step=first"):
			os.WriteFile(filepath.Join(dir, "a.txt"), nil, 0o644)
		case strings.Contains(prompt, "step=second"):
			os.WriteFile(filepath.Join(dir, "b.txt"), nil, 0o644)
		}
		return "done"
	}
	e, rep, _ := setup(t, flow, nil, &fakeVCS{origin: newOrigin(t)}, ag)
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if len(ag.calls) != 2 {
		t.Fatalf("calls = %q", ag.calls)
	}
	for i, want := range []string{"step=first err=command failed: exit status 1 out=first-boom", "step=second err=command failed: exit status 3 out=second-boom"} {
		if !strings.Contains(ag.calls[i], want) {
			t.Errorf("call %d = %q, want %q", i, ag.calls[i], want)
		}
	}
}

// Before any routed failure, {{.Failure.*}} renders empty, not an error.
func TestFailureDataEmpty(t *testing.T) {
	out, err := render("t", "[{{.Failure.Step}}|{{.Failure.Error}}]", map[string]any{"Failure": failureData(nil)})
	if err != nil || out != "[|]" {
		t.Fatalf("%q %v", out, err)
	}
}
