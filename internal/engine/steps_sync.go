package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/joaovescudero/drover/internal/config"
)

// stepSyncBase brings the work branch up to date with the base branch by
// merging origin/<base> into it (no history rewrite, so no force push).
//
// Outputs: updated (base had new commits), conflicts (merge stopped with
// conflicts — the working tree is left mid-merge for an agent to resolve;
// a following git.commit_push concludes the merge), files (conflicted
// paths), files_md (bullet list for prompts).
//
// with:
//
//	fail_on_conflict: false  # true = step failure instead of conflicts=true
func (e *Engine) stepSyncBase(ctx context.Context, step config.Step, w map[string]any) (map[string]any, error) {
	if err := e.ensureWorkspace(ctx, step.ID); err != nil {
		return nil, err
	}
	e.abortStuckRebase(ctx, step.ID)
	// Someone may have retargeted the PR (the dev's way to move a run to
	// another base): merge the base the PR is on now, not the old one.
	if e.State.PR != nil {
		if err := e.refreshPR(ctx); err != nil {
			e.Reporter.Event(step.ID, "warn", "could not read the PR's base: "+err.Error())
		} else if _, err := e.followPRBase(ctx, step.ID); err != nil {
			return nil, err
		}
	}
	_, repo, err := e.vcs()
	if err != nil {
		return nil, err
	}
	g, err := e.gitFor(e.State.Dir)
	if err != nil {
		return nil, err
	}
	base := e.runBase(w, repo.BaseBranch)
	// A previous visit may have stopped mid-merge (agent failed); start clean.
	if _, err := g.Run(ctx, "rev-parse", "--verify", "--quiet", "MERGE_HEAD"); err == nil {
		_, _ = g.Run(ctx, "merge", "--abort")
	}
	if _, err := g.Run(ctx, "fetch", "origin", base); err != nil {
		return nil, err
	}
	ref := "origin/" + base
	if _, err := g.Run(ctx, "merge-base", "--is-ancestor", ref, "HEAD"); err == nil {
		e.Reporter.Event(step.ID, "info", "branch already up to date with "+base)
		return map[string]any{"updated": false, "conflicts": false, "files": []any{}, "files_md": ""}, nil
	}
	if _, err := g.Run(ctx, "merge", "--no-edit", "--no-ff", ref); err == nil {
		e.Reporter.Event(step.ID, "info", "merged "+base+" into "+e.State.Branch+" (no conflicts)")
		return map[string]any{"updated": true, "conflicts": false, "files": []any{}, "files_md": ""}, nil
	} else {
		out, _ := g.Run(ctx, "diff", "--name-only", "--diff-filter=U")
		if strings.TrimSpace(out) == "" {
			_, _ = g.Run(ctx, "merge", "--abort")
			return nil, err
		}
		files := strings.Split(strings.TrimSpace(out), "\n")
		var md strings.Builder
		list := make([]any, len(files))
		for i, f := range files {
			list[i] = f
			fmt.Fprintf(&md, "- `%s`\n", f)
		}
		e.Reporter.Event(step.ID, "info", fmt.Sprintf("merge of %s has conflicts in %d file(s): %s", base, len(files), strings.Join(files, ", ")))
		res := map[string]any{"updated": true, "conflicts": true, "files": list, "files_md": md.String()}
		if bl(w, "fail_on_conflict", false) {
			_, _ = g.Run(ctx, "merge", "--abort")
			return res, failf("merge conflicts with %s", base)
		}
		return res, nil
	}
}

// leftoverConflicts returns "file:line" entries of staged conflict markers
// while a merge is in progress, so a half-resolved merge is never committed.
func leftoverConflicts(ctx context.Context, g interface {
	Run(context.Context, ...string) (string, error)
}) []string {
	if _, err := g.Run(ctx, "rev-parse", "--verify", "--quiet", "MERGE_HEAD"); err != nil {
		return nil
	}
	out, _ := g.Run(ctx, "diff", "--cached", "--check", "HEAD")
	var bad []string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "leftover conflict marker") {
			bad = append(bad, strings.TrimSuffix(strings.TrimSpace(l), ": leftover conflict marker"))
		}
	}
	if u, _ := g.Run(ctx, "diff", "--name-only", "--diff-filter=U"); strings.TrimSpace(u) != "" {
		bad = append(bad, strings.Split(strings.TrimSpace(u), "\n")...)
	}
	return bad
}
