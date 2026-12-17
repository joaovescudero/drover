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
)

const baseProject = `
id: demo
tracker: {type: none}
repos:
  - {name: app, type: github, owner: o, repo: r, token: secret:T, commands: {test: "test -f feature.txt"}, base_branches: ["release/*"]}
git: {author_name: Bot, author_email: bot@example.com}
`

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

func TestRefineSetsRunBase(t *testing.T) {
	origin := newOriginWithRelease(t)
	fv := &fakeVCS{origin: origin}
	var prompts []string
	e, rep, _ := setup(t, refineBaseFlow, map[string]string{"project.yaml": baseProject}, fv, baseAgent(t, "release/1.0", &prompts))
	status, err := e.Execute(context.Background())
	if err != nil || status != model.StatusSucceeded {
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

func TestRefineBaseNotAllowed(t *testing.T) {
	origin := newOriginWithRelease(t)
	fv := &fakeVCS{origin: origin}
	var prompts []string
	e, rep, _ := setup(t, refineBaseFlow, map[string]string{"project.yaml": baseProject}, fv, baseAgent(t, "hotfix/x", &prompts))
	status, _ := e.Execute(context.Background())
	if status != model.StatusFailed {
		t.Fatalf("status=%s\n%s", status, strings.Join(rep.events, "\n"))
	}
	if !strings.Contains(strings.Join(rep.events, "\n"), `cannot move the run to base "hotfix/x"`) {
		t.Errorf("missing refusal:\n%s", strings.Join(rep.events, "\n"))
	}
	if e.State.Base != "" {
		t.Errorf("state base = %q", e.State.Base)
	}
}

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
	if err != nil || status != model.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if e.State.Base != "release/1.0" {
		t.Errorf("state base = %q", e.State.Base)
	}
	if got := filesOn(t, origin, e.State.Branch); got != "README.md feature.txt release.txt" {
		t.Errorf("branch files = %q, want the release's plus feature.txt (no main-only.txt)", got)
	}
	if head := headOf(origin, e.State.Branch); !strings.HasPrefix(head, e.State.LastPushSHA) || e.State.LastPushSHA == "" {
		t.Errorf("LastPushSHA %q, origin head %q", e.State.LastPushSHA, head)
	}
}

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
	retargeted := make(chan string, 1)
	go func() {
		for {
			time.Sleep(5 * time.Millisecond)
			fv.mu.Lock()
			if fv.pr != nil {
				fv.pr.Base = "release/1.0"
				retargeted <- headOf(origin, fv.pr.Branch)
				fv.mu.Unlock()
				return
			}
			fv.mu.Unlock()
		}
	}()
	status, err := e.Execute(context.Background())
	events := strings.Join(rep.events, "\n")
	if err != nil || status != model.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, events)
	}
	if e.State.Base != "release/1.0" || fv.pr.Base != "release/1.0" {
		t.Errorf("state base %q, PR base %q; want release/1.0", e.State.Base, fv.pr.Base)
	}
	pushed := <-retargeted
	head := headOf(origin, e.State.Branch)
	if pushed == "" || head == pushed || !isAncestor(origin, pushed, head) {
		t.Errorf("branch on origin not fast-forwarded with the merge: was %q, now %q\n%s", pushed, head, events)
	}
	if e.State.LastPushSHA == "" || !strings.HasPrefix(head, e.State.LastPushSHA) {
		t.Errorf("LastPushSHA %q, origin head %q", e.State.LastPushSHA, head)
	}
	merges, _ := exec.Command("git", "-C", origin, "rev-list", "--merges", pushed+".."+head).Output()
	if !isAncestor(origin, "release/1.0", head) || len(strings.TrimSpace(string(merges))) == 0 {
		t.Errorf("release/1.0 not merged into the pushed branch\n%s", events)
	}
	for _, f := range []string{"feature.txt", "main-only.txt", "release.txt"} {
		if _, err := os.Stat(filepath.Join(e.State.Dir, f)); err != nil {
			t.Errorf("%s missing after the merge: %v", f, err)
		}
	}
}

func TestNoCodeCheckedAgainstRunBase(t *testing.T) {
	origin := newOriginWithRelease(t)
	fv := &fakeVCS{origin: origin}
	ag := &fakeAgent{}
	ag.act = func(dir, prompt string) string {
		return "```json\n{\"base_branch\": \"release/1.0\", \"no_code\": true, \"reason\": \"already fixed there\"}\n```"
	}
	flow := `
steps:
  - {id: prepare, type: workspace.prepare}
  - id: refine
    type: agent
    with: {prompt: "refine", output: json, set_base: true}
    on_no_code: done
  - {id: push, type: git.commit_push}
  - {id: done, type: log, with: {message: "ok"}, next: end}
`
	e, rep, _ := setup(t, flow, map[string]string{"project.yaml": baseProject}, fv, ag)
	status, err := e.Execute(context.Background())
	if err != nil || status != model.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if _, pushed := e.State.Steps["push"]; pushed {
		t.Errorf("push ran: no_code did not route to on_no_code")
	}
}
