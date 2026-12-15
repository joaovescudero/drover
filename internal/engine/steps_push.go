package engine

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/joaovescudero/drover/internal/workspace"
)

// isWorkflowScopeRefusal reports whether a git push error is GitHub refusing
// to create/update a file under .github/workflows/ because the token lacks
// the `workflow` scope (OAuth App / PAT) or the workflows permission
// (GitHub App / fine-grained token).
func isWorkflowScopeRefusal(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "refusing to allow") && strings.Contains(m, "workflow") &&
		(strings.Contains(m, "scope") || strings.Contains(m, "permission"))
}

var workflowFileRe = regexp.MustCompile("(?i)update workflow\\s+`?([^`\\s)]*/[^`\\s)]+)")

// pushAfterBaseMerge handles a push refused for the workflow scope. When the
// branch is new on origin, the refusal usually means the base advanced with
// changes to .github/workflows/ since the branch was cut: GitHub compares the
// new ref with the default branch, sees the old workflow file as a change and
// refuses it. Merging origin/<base> and pushing once more fixes that. If the
// branch already exists, there is nothing to merge, the merge conflicts or
// the retry is refused again, it returns an environment failure (the token
// needs the workflow scope). On success it returns the number of commits
// pushed.
func (e *Engine) pushAfterBaseMerge(ctx context.Context, stepID string, g *workspace.Git, base string, args []string, pushErr error) (int, error) {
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
			if _, err := g.Run(ctx, args...); err == nil {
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

// mergeBase fetches origin/<base> and merges it into HEAD when HEAD doesn't
// contain it yet (no fast-forward, like git.sync_base). On a failed merge it
// aborts, leaving the working tree as before. merged is false when HEAD
// already contains the base.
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
