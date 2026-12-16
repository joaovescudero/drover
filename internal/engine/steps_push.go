package engine

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/joaovescudero/drover/internal/workspace"
)

func isWorkflowScopeRefusal(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "refusing to allow") && strings.Contains(m, "workflow") &&
		(strings.Contains(m, "scope") || strings.Contains(m, "permission"))
}

var workflowFileRe = regexp.MustCompile("(?i)update workflow\\s+`?([^`\\s)]*/[^`\\s)]+)")

func (e *Engine) pushAfterBaseMerge(ctx context.Context, stepID string, g *workspace.Git, base string, force bool, pushErr error) (int, error) {
	why := "the branch already exists on the remote"
	if _, err := g.Run(ctx, "ls-remote", "--exit-code", "--heads", "origin", e.State.Branch); err != nil {
		merged, err := mergeBase(ctx, g, base)
		switch {
		case err != nil:
			why = "the merge of origin/" + base + " failed (" + firstLine(err.Error()) + ")"
		case !merged:
			why = "the branch already contains origin/" + base
		default:
			e.Reporter.Event(stepID, "warn", fmt.Sprintf("base %s moved ahead with workflow changes; merging origin/%s before the first push", base, base))
			n, err := g.Ahead(ctx, "origin/"+base)
			if err != nil {
				return 0, err
			}
			if err := g.PushBranch(ctx, e.State.Branch, force); err == nil {
				return n, nil
			} else if !isWorkflowScopeRefusal(err.Error()) {
				return 0, err
			} else {
				pushErr = err
			}
			why = "the refusal persisted after merging origin/" + base
		}
	}
	file := ".github/workflows/"
	if m := workflowFileRe.FindStringSubmatch(pushErr.Error()); m != nil {
		file = m[1]
	}
	return 0, envf("%s", e.Secrets.Redact(fmt.Sprintf(
		"GitHub refused the push of %s (change to `%s`): the project's git token lacks permission to change .github/workflows/ (%s). "+
			"To fix: gh token → `gh auth refresh -h github.com -s workflow`; classic PAT → include the `workflow` scope; "+
			"fine-grained → \"Workflows: write\" permission",
		e.State.Branch, file, why)))
}

func mergeBase(ctx context.Context, g *workspace.Git, base string) (merged bool, err error) {
	if _, err := g.Run(ctx, "fetch", "origin", base); err != nil {
		return false, err
	}
	ref := "origin/" + base
	if _, err := g.Run(ctx, "merge-base", "--is-ancestor", ref, "HEAD"); err == nil {
		return false, nil
	}
	if _, err := g.Run(ctx, "merge", "--no-edit", "--no-ff", ref); err != nil {
		_, _ = g.Run(ctx, "merge", "--abort")
		return false, err
	}
	return true, nil
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}
