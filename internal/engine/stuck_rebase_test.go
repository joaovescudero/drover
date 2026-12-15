package engine

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/protocol"
)

// Initech #2188: an agent started `git -C <dir> rebase` and was then denied
// --continue/--abort, leaving the checkout mid-rebase on a detached HEAD;
// the next push failed. The workflow's git steps abort such a leftover and
// carry on from the branch as it was.
func TestCommitPushAbortsStuckRebase(t *testing.T) {
	const flow = `
steps:
  - {id: prepare, type: workspace.prepare}
  - id: implement
    type: agent
    with: {prompt: "implement"}
  - {id: push, type: git.commit_push, next: end}
`
	ag := &fakeAgent{}
	ag.act = func(dir, prompt string) string {
		os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644)
		git(t, dir, "add", "a.txt")
		git(t, dir, "commit", "-q", "-m", "feat: a")
		os.WriteFile(filepath.Join(dir, "b.txt"), []byte("b\n"), 0o644)
		git(t, dir, "add", "b.txt")
		git(t, dir, "commit", "-q", "-m", "feat: b")
		// stops after replaying the first commit: rebase left in progress
		cmd := exec.Command("git", "rebase", "--exec", "false", "HEAD~2")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if err := cmd.Run(); err == nil {
			t.Fatal("rebase did not stop")
		}
		if _, err := os.Stat(filepath.Join(dir, ".git", "rebase-merge")); err != nil {
			t.Fatalf("no rebase in progress: %v", err)
		}
		return "done"
	}
	fv := &fakeVCS{origin: newOrigin(t)}
	e, rep, _ := setup(t, flow, nil, fv, ag)
	status, err := e.Execute(context.Background())
	log := strings.Join(rep.events, "\n")
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, log)
	}
	if !strings.Contains(log, "found an unfinished rebase in the checkout") {
		t.Errorf("no abort event:\n%s", log)
	}
	out, _ := exec.Command("git", "-C", fv.origin, "log", "--format=%s", e.State.Branch).Output()
	if got := string(out); !strings.Contains(got, "feat: a") || !strings.Contains(got, "feat: b") {
		t.Errorf("pushed branch log = %q", got)
	}
}
