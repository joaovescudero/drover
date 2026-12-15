package engine

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

const baseProject = `
id: demo
tracker: {type: none}
repos:
  - {name: app, type: github, owner: o, repo: r, token: secret:T, commands: {test: "test -f feature.txt"}, base_branches: ["release/*"]}
git: {author_name: Bot, author_email: bot@example.com}
`

// newOriginWithRelease is newOrigin plus a release/1.0 branch and a main
// that moved on after it: each has a file the other lacks.
func newOriginWithRelease(t *testing.T) string {
	origin := newOrigin(t)
	w := filepath.Join(t.TempDir(), "w")
	git(t, filepath.Dir(w), "clone", origin, w)
	git(t, w, "checkout", "-b", "release/1.0")
	os.WriteFile(filepath.Join(w, "release.txt"), []byte("r\n"), 0o644)
	git(t, w, "add", ".")
	git(t, w, "commit", "-m", "release fix")
	git(t, w, "push", "origin", "release/1.0")
	git(t, w, "checkout", "main")
	os.WriteFile(filepath.Join(w, "main-only.txt"), []byte("m\n"), 0o644)
	git(t, w, "add", ".")
	git(t, w, "commit", "-m", "main moves on")
	git(t, w, "push", "origin", "main")
	return origin
}

// filesOn lists the files at the tip of branch in the bare origin.
func filesOn(t *testing.T, origin, branch string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", origin, "ls-tree", "--name-only", "refs/heads/"+branch).Output()
	if err != nil {
		t.Fatalf("ls-tree %s: %v", branch, err)
	}
	return strings.Join(strings.Fields(string(out)), " ")
}

func baseAgent(t *testing.T, base string, prompts *[]string) *fakeAgent {
	ag := &fakeAgent{}
	ag.act = func(dir, prompt string) string {
		*prompts = append(*prompts, prompt)
		switch {
		case strings.HasPrefix(prompt, "refine"):
			return "```json\n{\"ready\": true, \"base_branch\": \"" + base + "\"}\n```"
		case strings.HasPrefix(prompt, "implement"):
			os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("ok\n"), 0o644)
			return "done"
		}
		t.Fatalf("unexpected prompt %q", prompt)
		return ""
	}
	return ag
}

const refineBaseFlow = `
steps:
  - {id: prepare, type: workspace.prepare}
  - id: refine
    type: agent
    with: {prompt: "refine", output: json, set_base: true}
  - id: implement
    type: agent
    with: {prompt: "implement on {{.Repo.BaseBranch}}"}
  - {id: push, type: git.commit_push}
  - {id: pr, type: vcs.open_pr, with: {body: "body"}}
  - id: checks
    type: vcs.wait_checks
    with: {interval: 10ms, timeout: 2s}
  - {id: done, type: log, with: {message: "ok"}, next: end}
`

// A refinement that names a release branch moves the run there before any
// code is written: the branch is cut from the release, the PR targets it and
// the prompts see it as the base.
func TestRefineSetsRunBase(t *testing.T) {
	origin := newOriginWithRelease(t)
	fv := &fakeVCS{origin: origin}
	var prompts []string
	e, rep, _ := setup(t, refineBaseFlow, map[string]string{"project.yaml": baseProject}, fv, baseAgent(t, "release/1.0", &prompts))
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if e.State.Base != "release/1.0" || fv.pr.Base != "release/1.0" {
		t.Errorf("state base %q, PR base %q; want release/1.0", e.State.Base, fv.pr.Base)
	}
	if got := filesOn(t, origin, e.State.Branch); got != "README.md feature.txt release.txt" {
		t.Errorf("branch files = %q, want the release's plus feature.txt", got)
	}
	if prompts[1] != "implement on release/1.0" {
		t.Errorf("implement prompt = %q", prompts[1])
	}
}

// A base outside base_branches fails the step instead of moving the run.
func TestRefineBaseNotAllowed(t *testing.T) {
	origin := newOriginWithRelease(t)
	fv := &fakeVCS{origin: origin}
	var prompts []string
	e, rep, _ := setup(t, refineBaseFlow, map[string]string{"project.yaml": baseProject}, fv, baseAgent(t, "hotfix/x", &prompts))
	status, _ := e.Execute(context.Background())
	if status != protocol.StatusFailed {
		t.Fatalf("status=%s\n%s", status, strings.Join(rep.events, "\n"))
	}
	if !strings.Contains(strings.Join(rep.events, "\n"), `cannot move the run to base "hotfix/x"`) {
		t.Errorf("missing refusal:\n%s", strings.Join(rep.events, "\n"))
	}
	if e.State.Base != "" {
		t.Errorf("state base = %q", e.State.Base)
	}
}

// The dev retargets the open PR on the host: the run follows it, replaying
// only its own commits on the new base and force-pushing the branch.
func TestRetargetedPRMovesRun(t *testing.T) {
	origin := newOriginWithRelease(t)
	pending := make([]string, 30)
	for i := range pending {
		pending[i] = model.CheckPending
	}
	fv := &fakeVCS{origin: origin, checks: pending}
	var prompts []string
	flow := strings.Replace(refineBaseFlow, `with: {prompt: "refine", output: json, set_base: true}`, `with: {prompt: "refine", output: json}`, 1)
	e, rep, _ := setup(t, flow, map[string]string{"project.yaml": baseProject}, fv, baseAgent(t, "release/1.0", &prompts))
	go func() {
		for {
			time.Sleep(5 * time.Millisecond)
			fv.mu.Lock()
			if fv.pr != nil {
				fv.pr.Base = "release/1.0"
				fv.mu.Unlock()
				return
			}
			fv.mu.Unlock()
		}
	}()
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if e.State.Base != "release/1.0" {
		t.Errorf("state base = %q", e.State.Base)
	}
	if got := filesOn(t, origin, e.State.Branch); got != "README.md feature.txt release.txt" {
		t.Errorf("branch files = %q, want the release's plus feature.txt (no main-only.txt)", got)
	}
	if !strings.Contains(strings.Join(rep.events, "\n"), "force-pushed") {
		t.Errorf("no force push event:\n%s", strings.Join(rep.events, "\n"))
	}
	if head := headOf(origin, e.State.Branch); !strings.HasPrefix(head, e.State.LastPushSHA) || e.State.LastPushSHA == "" {
		t.Errorf("LastPushSHA %q, origin head %q", e.State.LastPushSHA, head)
	}
}

// The run's commits build on a file only the old base has (a release cut
// before main moved on): replaying them on the release conflicts, so the run
// moves by merging the release in, keeping its history and retargeting the PR.
func TestRetargetMovesByMergeWhenReplayConflicts(t *testing.T) {
	origin := newOriginWithRelease(t)
	pending := make([]string, 30)
	for i := range pending {
		pending[i] = model.CheckPending
	}
	fv := &fakeVCS{origin: origin, checks: pending}
	ag := &fakeAgent{}
	ag.act = func(dir, prompt string) string {
		switch {
		case strings.HasPrefix(prompt, "refine"):
			return "```json\n{\"ready\": true}\n```"
		case strings.HasPrefix(prompt, "implement"):
			os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("ok\n"), 0o644)
			os.WriteFile(filepath.Join(dir, "main-only.txt"), []byte("m\nmore\n"), 0o644)
			return "done"
		}
		t.Fatalf("unexpected prompt %q", prompt)
		return ""
	}
	flow := strings.Replace(refineBaseFlow, `with: {prompt: "refine", output: json, set_base: true}`, `with: {prompt: "refine", output: json}`, 1)
	e, rep, _ := setup(t, flow, map[string]string{"project.yaml": baseProject}, fv, ag)
	go func() {
		for {
			time.Sleep(5 * time.Millisecond)
			fv.mu.Lock()
			if fv.pr != nil {
				fv.pr.Base = "release/1.0"
				fv.mu.Unlock()
				return
			}
			fv.mu.Unlock()
		}
	}()
	status, err := e.Execute(context.Background())
	events := strings.Join(rep.events, "\n")
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, events)
	}
	if e.State.Base != "release/1.0" || fv.pr.Base != "release/1.0" {
		t.Errorf("state base %q, PR base %q; want release/1.0", e.State.Base, fv.pr.Base)
	}
	if !strings.Contains(events, "moving it by merge") || !strings.Contains(events, "merged release/1.0 into") {
		t.Errorf("no merge fallback events:\n%s", events)
	}
	if strings.Contains(events, "force-pushed") {
		t.Errorf("history rewritten:\n%s", events)
	}
	for _, f := range []string{"feature.txt", "main-only.txt", "release.txt"} {
		if _, err := os.Stat(filepath.Join(e.State.Dir, f)); err != nil {
			t.Errorf("%s missing after the merge: %v", f, err)
		}
	}
}
