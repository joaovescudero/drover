package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/workspace"
)

func (e *Engine) stepSyncBase(ctx context.Context, step config.Step, w *params) (map[string]any, error) {
	failOnConflict := bl(w, "fail_on_conflict", false)
	if w.err != nil {
		return nil, w.err
	}
	if err := e.ensureWorkspace(ctx, step.ID); err != nil {
		return nil, err
	}
	e.abortStuckRebase(ctx, step.ID)
	if e.State.PR != nil {
		if err := e.refreshPR(ctx); err != nil {
			e.Reporter.Event(step.ID, protocol.EventWarn, "could not read the PR's base: "+err.Error())
		} else if _, err := e.followPRBase(ctx, step.ID); err != nil {
			return nil, err
		}
	}
	g, err := e.gitFor(e.State.Dir)
	if err != nil {
		return nil, err
	}
	base := e.stepBase(w)
	if g.InProgress(ctx, workspace.OpMerge) {
		if err := g.Abort(ctx, workspace.OpMerge); err != nil {
			return nil, err
		}
	}
	updated, files, err := g.MergeOrigin(ctx, base)
	switch {
	case err != nil:
		return nil, err
	case !updated:
		e.Reporter.Event(step.ID, protocol.EventInfo, "branch already up to date with "+base)
		return map[string]any{"updated": false, "conflicts": false, "files": []any{}, "files_md": ""}, nil
	case len(files) == 0:
		e.Reporter.Event(step.ID, protocol.EventInfo, "merged "+base+" into "+e.State.Branch+" (no conflicts)")
		return map[string]any{"updated": true, "conflicts": false, "files": []any{}, "files_md": ""}, nil
	}
	var md strings.Builder
	list := make([]any, len(files))
	for i, f := range files {
		list[i] = f
		fmt.Fprintf(&md, "- `%s`\n", f)
	}
	e.Reporter.Event(step.ID, protocol.EventInfo, fmt.Sprintf("merge of %s has conflicts in %d file(s): %s", base, len(files), strings.Join(files, ", ")))
	res := map[string]any{"updated": true, "conflicts": true, "files": list, "files_md": md.String()}
	if failOnConflict {
		if err := g.Abort(ctx, workspace.OpMerge); err != nil {
			return res, err
		}
		return res, failf("merge conflicts with %s", base)
	}
	return res, nil
}
