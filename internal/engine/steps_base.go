package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/textutil"
	"github.com/joaovescudero/drover/internal/workspace"
)

func (e *Engine) moveToBase(ctx context.Context, stepID, base string) error {
	_, repo, err := e.vcs()
	if err != nil {
		return err
	}
	old := e.runBase()
	if base == old {
		return nil
	}
	if !repo.AllowsBase(base) {
		allowed := append([]string{repo.BaseBranch}, repo.BaseBranches...)
		return failf("cannot move the run to base %q: the repo allows only %s (base_branch/base_branches in project.yaml)",
			base, strings.Join(allowed, ", "))
	}
	if err := e.ensureWorkspace(ctx, stepID); err != nil {
		return err
	}
	e.abortStuckRebase(ctx, stepID)
	g, err := e.gitFor(e.State.Dir)
	if err != nil {
		return err
	}
	if _, err := g.Run(ctx, "fetch", "origin", old, base); err != nil {
		return err
	}
	own, _ := g.Run(ctx, "rev-list", "--count", "--no-merges", "origin/"+old+"..HEAD")
	own = strings.TrimSpace(own)
	if _, err := g.Run(ctx, "rebase", "--autostash", "--onto", "origin/"+base, "origin/"+old); err != nil {
		if aerr := g.Abort(ctx, workspace.OpRebase); aerr != nil {
			return fmt.Errorf("replay %s on %s: %v; abort: %w", e.State.Branch, base, err, aerr)
		}
		e.Reporter.Event(stepID, protocol.EventWarn, fmt.Sprintf("replaying the %s commit(s) of %s on %s conflicts; moving it by merge "+
			"instead: the PR also carries the commits of %s that %s lacks", own, e.State.Branch, base, old, base))
		return e.mergeIntoBase(ctx, stepID, g, old, base)
	}
	e.State.Base = base
	e.Reporter.Event(stepID, protocol.EventInfo, fmt.Sprintf("moved the run from base %s to %s (%s commit(s) replayed)", old, base, own))

	if pushed, err := e.pushOnNewBase(ctx, g, base); err != nil {
		return err
	} else if pushed {
		e.Reporter.Event(stepID, protocol.EventInfo, fmt.Sprintf("force-pushed %s on %s (%s)", e.State.Branch, base, textutil.ShortSHA(e.State.LastPushSHA)))
	}
	return e.retargetPR(ctx, stepID, base)
}

func (e *Engine) pushOnNewBase(ctx context.Context, g *workspace.Git, base string) (bool, error) {
	was, err := g.RemoteBranchSHA(ctx, e.State.Branch)
	if err != nil || was == "" {
		return false, err
	}
	lease := fmt.Sprintf("--force-with-lease=refs/heads/%s:%s", e.State.Branch, was)
	if _, err := g.Run(ctx, "push", lease, "origin", "HEAD:refs/heads/"+e.State.Branch); err != nil {
		return false, fmt.Errorf("push %s on its new base %s: %w", e.State.Branch, base, err)
	}
	sha, _ := g.HeadSHA(ctx)
	e.State.LastPushSHA = strings.TrimSpace(sha)
	return true, nil
}

func (e *Engine) mergeIntoBase(ctx context.Context, stepID string, g *workspace.Git, old, base string) error {
	e.State.Base = base
	_, conflicts, err := g.MergeOrigin(ctx, base)
	switch {
	case len(conflicts) > 0:
		if err := g.Abort(ctx, workspace.OpMerge); err != nil {
			return err
		}
		e.Reporter.Event(stepID, protocol.EventInfo, fmt.Sprintf("moved the run from base %s to %s; merging %s conflicts, "+
			"git.sync_base brings it in", old, base, base))
	case err != nil:
		e.Reporter.Event(stepID, protocol.EventWarn, fmt.Sprintf("moved the run from base %s to %s; merging %s failed (%v), "+
			"git.sync_base brings it in", old, base, base, err))
	default:
		e.Reporter.Event(stepID, protocol.EventInfo, fmt.Sprintf("moved the run from base %s to %s; merged %s into %s",
			old, base, base, e.State.Branch))
		if pushed, err := e.pushOnNewBase(ctx, g, base); err != nil {
			return err
		} else if pushed {
			e.Reporter.Event(stepID, protocol.EventInfo, fmt.Sprintf("pushed %s with %s merged (%s)", e.State.Branch, base, textutil.ShortSHA(e.State.LastPushSHA)))
		}
	}
	return e.retargetPR(ctx, stepID, base)
}

func (e *Engine) retargetPR(ctx context.Context, stepID, base string) error {
	pr := e.State.PR
	if pr == nil || pr.State != model.PROpen || pr.Base == base {
		return nil
	}
	p, _, err := e.vcs()
	if err != nil {
		return err
	}
	if err := p.SetPRBase(ctx, pr, base); err != nil {
		return fmt.Errorf("retarget PR %s to %s: %w", pr.URL, base, err)
	}
	pr.Base = base
	e.Reporter.Event(stepID, protocol.EventInfo, fmt.Sprintf("retargeted PR %s to %s", pr.URL, base))
	return nil
}

func (e *Engine) followPRBase(ctx context.Context, stepID string) (bool, error) {
	pr := e.State.PR
	if pr == nil || pr.Base == "" || pr.State != model.PROpen {
		return false, nil
	}
	_, repo, err := e.vcs()
	if err != nil {
		return false, err
	}
	cur := e.runBase()
	if pr.Base == cur {
		return false, nil
	}
	if !repo.AllowsBase(pr.Base) {
		if e.warnedBase != pr.Base {
			e.warnedBase = pr.Base
			e.Reporter.Event(stepID, protocol.EventWarn, fmt.Sprintf("PR %s now targets %s, which the repo does not allow as a base "+
				"(base_branches in project.yaml); the run stays on %s", pr.URL, pr.Base, cur))
		}
		return false, nil
	}
	e.Reporter.Event(stepID, protocol.EventInfo, fmt.Sprintf("PR %s was retargeted to %s on the host", pr.URL, pr.Base))
	if err := e.moveToBase(ctx, stepID, pr.Base); err != nil {
		return false, err
	}
	return true, nil
}
