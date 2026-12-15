package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/protocol"
)

// pushFlow turns off the rebase before the first push, so these tests
// exercise the fallback for a push refused for the workflow scope.
const pushFlow = `
steps:
  - {id: prepare, type: workspace.prepare}
  - id: implement
    type: agent
    with: {prompt: "implement", output: json}
  - {id: push, type: git.commit_push, with: {require_changes: true, rebase: false}}
`

const refusal = "refusing to allow an OAuth App to create or update workflow `.github/workflows/x.yml` without `workflow` scope"

// workflowHook installs a pre-receive hook on origin that counts push
// attempts to branches other than main and, per mode, refuses them:
// "stale" refuses a new ref that doesn't contain main (what GitHub does when
// the base changed a workflow), "always" refuses with the workflow message,
// "generic" refuses with another message.
func workflowHook(t *testing.T, origin, mode string) (attempts func() int) {
	t.Helper()
	count := filepath.Join(origin, "attempts")
	script := `#!/bin/sh
while read old new ref; do
  [ "$ref" = refs/heads/main ] && continue
  echo x >> "` + count + `"
  case "` + mode + `" in
  stale)
    if [ "$old" = 0000000000000000000000000000000000000000 ] && ! git merge-base --is-ancestor refs/heads/main "$new"; then
      echo '` + refusal + `'; exit 1
    fi ;;
  always) echo '` + refusal + `'; exit 1 ;;
  generic) echo "protected branch hook declined"; exit 1 ;;
  esac
done
`
	if err := os.WriteFile(filepath.Join(origin, "hooks", "pre-receive"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return func() int {
		b, _ := os.ReadFile(count)
		return strings.Count(string(b), "x")
	}
}

// upstreamWorkflow advances main on origin with a workflow change (and,
// when readme != "", a README change).
func upstreamWorkflow(t *testing.T, origin, readme string) {
	c := filepath.Join(t.TempDir(), "c")
	git(t, filepath.Dir(c), "clone", "-q", origin, c)
	os.MkdirAll(filepath.Join(c, ".github", "workflows"), 0o755)
	os.WriteFile(filepath.Join(c, ".github", "workflows", "x.yml"), []byte("on: push\n"), 0o644)
	if readme != "" {
		os.WriteFile(filepath.Join(c, "README.md"), []byte(readme), 0o644)
	}
	git(t, c, "add", "-A")
	git(t, c, "commit", "-qm", "ci: workflow")
	git(t, c, "push", "-q", "origin", "main")
}

func runPushFlow(t *testing.T, mode, readme string) (status string, err error, e *Engine, attempts int, events string) {
	return runPushFlowWith(t, mode, readme, "")
}

// runPushFlowWith runs pushFlow; existing != "" creates that branch on
// origin (from main) before the run.
func runPushFlowWith(t *testing.T, mode, readme, existing string) (status string, err error, e *Engine, attempts int, events string) {
	return runFlowWith(t, pushFlow, mode, readme, existing)
}

func runFlowWith(t *testing.T, flow, mode, readme, existing string) (status string, err error, e *Engine, attempts int, events string) {
	t.Helper()
	origin := newOrigin(t)
	if existing != "" {
		git(t, origin, "branch", existing, "main")
	}
	count := workflowHook(t, origin, mode)
	ag := &fakeAgent{}
	ag.act = func(dir, prompt string) string {
		if readme != "" {
			os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello feature\n"), 0o644)
		}
		os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("ok\n"), 0o644)
		// the base moves with a workflow change while the agent works
		upstreamWorkflow(t, origin, readme)
		return "```json\n{\"summary\": \"x\"}\n```"
	}
	e, rep, _ := setup(t, flow, nil, &fakeVCS{origin: origin}, ag)
	status, err = e.Execute(context.Background())
	return status, err, e, count(), strings.Join(rep.events, "\n")
}

func TestPushWorkflowScopeMergesBase(t *testing.T) {
	status, err, e, attempts, events := runPushFlow(t, "stale", "")
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, events)
	}
	if attempts != 2 || !strings.Contains(events, "moved ahead with workflow changes") {
		t.Fatalf("attempts=%d\n%s", attempts, events)
	}
	out := e.State.Steps["push"]
	if out["pushed"] != true {
		t.Fatalf("outputs = %v", out)
	}
	g, _ := e.gitFor(e.State.Dir)
	head, _ := g.Run(context.Background(), "rev-parse", "origin/"+e.State.Branch)
	if out["sha"] != head {
		t.Fatalf("sha %v != pushed %s", out["sha"], head)
	}
	if _, err := g.Run(context.Background(), "merge-base", "--is-ancestor", "origin/main", "origin/"+e.State.Branch); err != nil {
		t.Fatalf("pushed branch lacks main: %v", err)
	}
}

// With the default rebase before the first push, a base that moved with a
// workflow change is never refused: the first push already contains it.
func TestPushRebaseAvoidsWorkflowRefusal(t *testing.T) {
	flow := strings.Replace(pushFlow, ", rebase: false", "", 1)
	status, err, e, attempts, events := runFlowWith(t, flow, "stale", "", "")
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, events)
	}
	if attempts != 1 || strings.Contains(events, "moved ahead with workflow changes") {
		t.Fatalf("attempts=%d\n%s", attempts, events)
	}
	g, _ := e.gitFor(e.State.Dir)
	if _, err := g.Run(context.Background(), "merge-base", "--is-ancestor", "origin/main", "origin/"+e.State.Branch); err != nil {
		t.Fatalf("pushed branch lacks main: %v", err)
	}
}

func TestPushWorkflowScopePersistent(t *testing.T) {
	status, err, _, attempts, events := runPushFlow(t, "always", "")
	if status != protocol.StatusFailed || !IsStepFailure(err) || !isEnvFailure(err) {
		t.Fatalf("status=%s err=%v\n%s", status, err, events)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
	for _, want := range []string{"gh auth refresh -h github.com -s workflow", ".github/workflows/x.yml", "Workflows: write"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
}

func TestPushWorkflowScopeConflict(t *testing.T) {
	status, err, e, attempts, events := runPushFlow(t, "stale", "hello upstream\n")
	if status != protocol.StatusFailed || !IsStepFailure(err) || !isEnvFailure(err) || !strings.Contains(err.Error(), "-s workflow") {
		t.Fatalf("status=%s err=%v\n%s", status, err, events)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
	g, _ := e.gitFor(e.State.Dir)
	if st, _ := g.Run(context.Background(), "status", "--porcelain"); st != "" {
		t.Fatalf("working tree not clean:\n%s", st)
	}
	if _, err := g.Run(context.Background(), "rev-parse", "--verify", "--quiet", "MERGE_HEAD"); err == nil {
		t.Fatal("merge left in progress")
	}
}

func TestPushWorkflowScopeExistingBranch(t *testing.T) {
	status, err, _, attempts, events := runPushFlowWith(t, "always", "", "ai/demo-1-add-the-feature")
	if status != protocol.StatusFailed || !isEnvFailure(err) || !strings.Contains(err.Error(), "already exists on the remote") {
		t.Fatalf("status=%s err=%v\n%s", status, err, events)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
}

func TestPushOtherRefusalUnchanged(t *testing.T) {
	status, err, e, attempts, events := runPushFlow(t, "generic", "")
	if status != protocol.StatusFailed || err == nil || IsStepFailure(err) {
		t.Fatalf("status=%s err=%v\n%s", status, err, events)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
	g, _ := e.gitFor(e.State.Dir)
	if _, err := g.Run(context.Background(), "fetch", "origin", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(context.Background(), "merge-base", "--is-ancestor", "origin/main", "HEAD"); err == nil {
		t.Fatal("base was merged for a generic refusal")
	}
}

func TestIsWorkflowScopeRefusal(t *testing.T) {
	for msg, want := range map[string]bool{
		refusal: true,
		"refusing to allow a GitHub App to create or update workflow `.github/workflows/a.yml` without `workflows` permission": true,
		"protected branch hook declined":            false,
		"! [rejected] HEAD -> x (non-fast-forward)": false,
	} {
		if got := isWorkflowScopeRefusal(msg); got != want {
			t.Errorf("isWorkflowScopeRefusal(%q) = %v", msg, got)
		}
	}
}
