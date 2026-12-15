package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/workspace"
)

const relocateFlow = `
steps:
  - {id: prepare, type: workspace.prepare}
  - id: implement
    type: agent
    with: {prompt: "implement", output: json}
  - {id: push, type: git.commit_push, with: {require_changes: true}}
  - {id: sync, type: git.sync_base}
  - id: again
    type: agent
    with: {prompt: "again", session: continue, output: json}
`

func relocateAgent() *fakeAgent {
	return &fakeAgent{act: func(dir, prompt string) string {
		if prompt == "implement" {
			os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("ok\n"), 0o644)
		}
		return "```json\n{\"summary\": \"x\"}\n```"
	}}
}

// pushMain advances main on origin with an unrelated commit.
func pushMain(t *testing.T, origin string) {
	c := filepath.Join(t.TempDir(), "c")
	git(t, filepath.Dir(c), "clone", "-q", origin, c)
	os.WriteFile(filepath.Join(c, "other.txt"), []byte("upstream\n"), 0o644)
	git(t, c, "add", ".")
	git(t, c, "commit", "-qm", "upstream change")
	git(t, c, "push", "-q", "origin", "main")
}

// moveHost runs the first engine's run to completion, then hands its state
// to a fresh engine (another host: its own data dir) whose State.Dir points
// at a path that does not exist here, as a retry from step from.
func moveHost(t *testing.T, fv *fakeVCS) (*Engine, *memReporter, *fakeAgent, string) {
	t.Helper()
	e, rep, _ := setup(t, relocateFlow, nil, fv, relocateAgent())
	if status, err := e.Execute(context.Background()); err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("first run: status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	old := "/nonexistent/Users/someone/.drover/workspaces/run1/app"
	ag := relocateAgent()
	e2, rep2, _ := setup(t, relocateFlow, nil, fv, ag)
	e2.State = e.State
	e2.State.Dir = old
	if len(e2.State.Sessions) == 0 {
		t.Fatalf("first run left no sessions")
	}
	e2.State.ResetForRetry("sync")
	return e2, rep2, ag, old
}

func warnsOf(rep *memReporter, sub string) []string {
	var out []string
	for _, ev := range rep.events {
		if strings.Contains(ev, " warn ") && strings.Contains(ev, sub) {
			out = append(out, ev)
		}
	}
	return out
}

// TestResumeOnOtherHostRecreatesWorkspace is a regression test: a run prepared on
// one worker is retried from sync on another, where State.Dir does not exist.
func TestResumeOnOtherHostRecreatesWorkspace(t *testing.T) {
	origin := newOrigin(t)
	fv := &fakeVCS{origin: origin}
	e, rep, ag, old := moveHost(t, fv)
	pushMain(t, origin)
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	want := filepath.Join(e.Layout.Run(e.RunID), "app")
	if e.State.Dir != want {
		t.Fatalf("Dir = %q, want %q", e.State.Dir, want)
	}
	if e.State.Steps["sync"]["updated"] != true {
		t.Fatalf("sync = %v", e.State.Steps["sync"])
	}
	// the branch's pushed commit and main's new commit are both there
	for _, f := range []string{"feature.txt", "other.txt"} {
		if _, err := os.Stat(filepath.Join(want, f)); err != nil {
			t.Fatalf("%s missing in re-created workspace: %v", f, err)
		}
	}
	if w := warnsOf(rep, "re-created"); len(w) != 1 || !strings.Contains(w[0], old) || !strings.Contains(w[0], want) ||
		!strings.Contains(w[0], "origin/"+e.State.Branch) || !strings.HasPrefix(w[0], "[sync]") {
		t.Fatalf("warn events = %v\n%s", w, strings.Join(rep.events, "\n"))
	}
	// sessions from the old host are dropped: continue starts a new one
	if len(ag.reqs) != 1 || ag.reqs[0].SessionID != "" {
		t.Fatalf("agent reqs = %+v", ag.reqs)
	}
	if len(e.State.Sessions) != 1 || e.State.Sessions["main"] != "s1" {
		t.Fatalf("sessions = %v", e.State.Sessions)
	}
}

func TestResumeOtherHostBranchNotPushedWithPR(t *testing.T) {
	origin := newOrigin(t)
	fv := &fakeVCS{origin: origin}
	e, rep, _, old := moveHost(t, fv)
	e.State.Branch = "ai/never-pushed"
	e.State.PR = &model.PullRequest{ID: "7", Number: 7, Branch: e.State.Branch}
	status, err := e.Execute(context.Background())
	if status != protocol.StatusFailed || err == nil || !IsStepFailure(err) {
		t.Fatalf("status=%s err=%v (step failure=%v)", status, err, IsStepFailure(err))
	}
	if !strings.Contains(err.Error(), "not on origin") || !strings.Contains(err.Error(), "retry the run from the start") {
		t.Fatalf("err = %v", err)
	}
	if e.State.Dir != old {
		t.Fatalf("Dir = %q, want old %q", e.State.Dir, old)
	}
	if _, err := os.Stat(filepath.Join(e.Layout.Run(e.RunID), "app")); !os.IsNotExist(err) {
		t.Fatalf("a workspace was left behind: %v", err)
	}
	if w := warnsOf(rep, "re-created"); len(w) != 0 {
		t.Fatalf("unexpected warn: %v", w)
	}
}

func TestResumeOtherHostBranchNotPushedNoPR(t *testing.T) {
	origin := newOrigin(t)
	fv := &fakeVCS{origin: origin}
	e, rep, _, _ := moveHost(t, fv)
	e.State.Branch = "ai/never-pushed"
	e.State.PR = nil
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	g, err := e.gitFor(e.State.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := g.Run(context.Background(), "rev-parse", "--abbrev-ref", "HEAD"); b != "ai/never-pushed" {
		t.Fatalf("HEAD = %q", b)
	}
	if w := warnsOf(rep, "re-created"); len(w) != 1 || !strings.Contains(w[0], "origin/main") {
		t.Fatalf("warn events = %v", w)
	}
}

// A git step needs a prepared workspace, and a missing one can only be
// re-created when the run knows its branch.
func TestWorkspaceRequired(t *testing.T) {
	e, _, _ := setup(t, "steps:\n  - {id: push, type: git.commit_push}\n", nil, &fakeVCS{origin: newOrigin(t)}, relocateAgent())
	if status, err := e.Execute(context.Background()); status != protocol.StatusFailed || err == nil ||
		!strings.Contains(err.Error(), "workspace not prepared (add a workspace.prepare step first)") {
		t.Fatalf("no prepare: status=%s err=%v", status, err)
	}

	e, rep, _ := setup(t, relocateFlow, nil, &fakeVCS{origin: newOrigin(t)}, relocateAgent())
	if status, err := e.Execute(context.Background()); err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("first run: status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	e.State.Dir, e.State.Branch = "/nonexistent/app", ""
	e.State.ResetForRetry("sync")
	if status, err := e.Execute(context.Background()); status != protocol.StatusFailed || err == nil ||
		!strings.Contains(err.Error(), "missing on this host") {
		t.Fatalf("no branch: status=%s err=%v", status, err)
	}
}

// TestRetryAfterCleanupRecreatesWorkspace: the worker deleted the workspace
// of a finished run; a retry on the same host re-creates it from
// origin at the same path.
func TestRetryAfterCleanupRecreatesWorkspace(t *testing.T) {
	origin := newOrigin(t)
	fv := &fakeVCS{origin: origin}
	e, rep, _ := setup(t, relocateFlow, nil, fv, relocateAgent())
	if status, err := e.Execute(context.Background()); err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("first run: status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	dir := e.State.Dir
	trash, err := e.Layout.DiscardRun(e.RunID)
	if err != nil || trash == "" {
		t.Fatalf("DiscardRun: %q %v", trash, err)
	}
	if err := workspace.RemoveTree(trash); err != nil {
		t.Fatal(err)
	}
	e.State.ResetForRetry("sync")
	n := len(rep.events)
	if status, err := e.Execute(context.Background()); err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("retry: status=%s err=%v\n%s", status, err, strings.Join(rep.events[n:], "\n"))
	}
	if e.State.Dir != dir {
		t.Fatalf("Dir = %q, want %q", e.State.Dir, dir)
	}
	if _, err := os.Stat(filepath.Join(dir, "feature.txt")); err != nil {
		t.Fatalf("pushed work missing in re-created workspace: %v", err)
	}
	if w := warnsOf(rep, "re-created"); len(w) != 1 {
		t.Fatalf("warn events = %v", w)
	}
}
