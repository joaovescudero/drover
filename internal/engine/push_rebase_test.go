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

// commitUpstream pushes one commit writing file=content to branch on origin.
func commitUpstream(t *testing.T, origin, branch, file, content string) string {
	t.Helper()
	c := filepath.Join(t.TempDir(), "c")
	git(t, filepath.Dir(c), "clone", "-q", "-b", branch, origin, c)
	os.MkdirAll(filepath.Dir(filepath.Join(c, file)), 0o755)
	os.WriteFile(filepath.Join(c, file), []byte(content), 0o644)
	git(t, c, "add", "-A")
	git(t, c, "commit", "-qm", "upstream "+file)
	git(t, c, "push", "-q", "origin", branch)
	return headOf(origin, branch)
}

func isAncestor(origin, anc, desc string) bool {
	return exec.Command("git", "-C", origin, "merge-base", "--is-ancestor", anc, desc).Run() == nil
}

func countCommits(t *testing.T, origin, rng string) string {
	out, err := exec.Command("git", "-C", origin, "rev-list", "--count", rng).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

const rebaseFlow = `
steps:
  - {id: prepare, type: workspace.prepare}
  - id: implement
    type: agent
    with: {prompt: "implement", output: json}
  - {id: push, type: git.commit_push, with: {require_changes: true}}
  - id: more
    type: agent
    with: {prompt: "more", output: json}
  - {id: push_more, type: git.commit_push, with: {require_changes: true}}
  - {id: pr, type: vcs.open_pr, with: {body: "body"}, next: end}
`

// The base moves while the agent works (e.g. a CI workflow change): the
// first push replays the branch on the new base, so the PR does not revert
// it. Later pushes of the already-pushed branch are plain fast-forwards.
func TestCommitPushRebasesOnMovedBase(t *testing.T) {
	origin := newOrigin(t)
	fv := &fakeVCS{origin: origin}
	var moved, movedAgain string
	ag := &fakeAgent{act: func(dir, prompt string) string {
		switch prompt {
		case "implement":
			os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("ok\n"), 0o644)
			moved = commitUpstream(t, origin, "main", ".github/workflows/ci.yml", "on: push\n")
		case "more":
			os.WriteFile(filepath.Join(dir, "more.txt"), []byte("ok\n"), 0o644)
			movedAgain = commitUpstream(t, origin, "main", "other.txt", "x\n")
		}
		return "```json\n{\"summary\": \"x\"}\n```"
	}}
	e, rep, _ := setup(t, rebaseFlow, nil, fv, ag)
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	head := headOf(origin, e.State.Branch)
	if !isAncestor(origin, moved, head) {
		t.Fatalf("pushed branch is not on top of the moved base\n%s", strings.Join(rep.events, "\n"))
	}
	if isAncestor(origin, movedAgain, head) {
		t.Fatalf("second push rebased an already-pushed branch")
	}
	if n := countCommits(t, origin, "main.."+e.State.Branch); n != "2" {
		t.Fatalf("branch has %s commits over main, want 2 (no merge commit)", n)
	}
	if !strings.Contains(strings.Join(rep.events, "\n"), "rebased "+e.State.Branch+" on origin/main") {
		t.Fatalf("missing rebase event:\n%s", strings.Join(rep.events, "\n"))
	}
}

// A conflicting base change aborts the rebase and pushes the branch as is.
func TestCommitPushRebaseConflictPushesAsIs(t *testing.T) {
	origin := newOrigin(t)
	fv := &fakeVCS{origin: origin}
	var moved string
	ag := &fakeAgent{act: func(dir, prompt string) string {
		if prompt == "implement" {
			os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello feature\n"), 0o644)
			moved = commitUpstream(t, origin, "main", "README.md", "hello upstream\n")
		}
		return "```json\n{\"summary\": \"x\"}\n```"
	}}
	flow := `
steps:
  - {id: prepare, type: workspace.prepare}
  - id: implement
    type: agent
    with: {prompt: "implement", output: json}
  - {id: push, type: git.commit_push, with: {require_changes: true}, next: end}
`
	e, rep, _ := setup(t, flow, nil, fv, ag)
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	head := headOf(origin, e.State.Branch)
	if head == "" || isAncestor(origin, moved, head) {
		t.Fatalf("branch should be pushed un-rebased (head=%q)", head)
	}
	if !strings.Contains(strings.Join(rep.events, "\n"), "could not rebase") {
		t.Fatalf("missing warn event:\n%s", strings.Join(rep.events, "\n"))
	}
	out, _ := exec.Command("git", "-C", e.State.Dir, "status", "--porcelain").Output()
	if len(out) != 0 {
		t.Fatalf("workspace left dirty after aborted rebase: %s", out)
	}
}

// With workspace.prepare on another base, the rebase (and the PR) use that
// base, never the repo's base_branch.
func TestCommitPushRebasesOnRunBase(t *testing.T) {
	origin := newOrigin(t)
	seed := filepath.Join(t.TempDir(), "s")
	git(t, filepath.Dir(seed), "clone", "-q", origin, seed)
	git(t, seed, "push", "-q", "origin", "main:develop")
	fv := &fakeVCS{origin: origin}
	var onDevelop, onMain string
	ag := &fakeAgent{act: func(dir, prompt string) string {
		if prompt == "implement" {
			os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("ok\n"), 0o644)
			onDevelop = commitUpstream(t, origin, "develop", "dev.txt", "d\n")
			onMain = commitUpstream(t, origin, "main", "main.txt", "m\n")
		}
		return "```json\n{\"summary\": \"x\"}\n```"
	}}
	flow := `
steps:
  - {id: prepare, type: workspace.prepare, with: {base: develop}}
  - id: implement
    type: agent
    with: {prompt: "implement", output: json}
  - {id: push, type: git.commit_push, with: {require_changes: true}}
  - {id: pr, type: vcs.open_pr, with: {body: "body"}, next: end}
`
	e, rep, _ := setup(t, flow, nil, fv, ag)
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	head := headOf(origin, e.State.Branch)
	if !isAncestor(origin, onDevelop, head) {
		t.Fatalf("branch not rebased on develop\n%s", strings.Join(rep.events, "\n"))
	}
	if isAncestor(origin, onMain, head) {
		t.Fatalf("branch was rebased on main instead of the run's base")
	}
	if fv.pr == nil || fv.pr.Base != "develop" {
		t.Fatalf("PR base = %+v, want develop", fv.pr)
	}
}
