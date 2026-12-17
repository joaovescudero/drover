package worker

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/engine"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/tracker"
	"github.com/joaovescudero/drover/internal/vcs"
)

func (w *Worker) triggerClose(ctx context.Context) { w.startPass(ctx, &w.closes, "", w.processClose) }

func (w *Worker) processClose(ctx context.Context) {
	jobs := claimBatch(ctx, w, &w.closes, func(j protocol.CloseJob) string {
		if j.Run == nil {
			return ""
		}
		return j.Run.ID
	})
	for _, j := range jobs {
		if j.Run != nil {
			w.processCloseJob(ctx, j)
		}
	}
}

func (w *Worker) processCloseJob(ctx context.Context, j protocol.CloseJob) {
	w.work(ctx, &w.closes, j.Run.ID, j.Run.Project, func() (any, []any) {
		res := w.closeRun(ctx, j)
		return res, []any{"result_err", res.Error}
	})
}

func (w *Worker) closeRun(ctx context.Context, j protocol.CloseJob) protocol.CloseResult {
	run := j.Run
	redact := func(s string) string { return w.redactFor(run.Project, s) }
	rep := newReporter(w.api, run.ID, redact, w.log, w.cfg.ResultBackoff)
	var notes []protocol.Note
	res := protocol.CloseResult{OK: true}
	done := j.Done
	b := w.bundle(run.Project)
	if b == nil {
		res = protocol.CloseResult{Error: "project config not loaded on worker"}
	} else {
		c := &closer{job: j, project: &b.Project, redact: redact, event: func(kind, msg string) { rep.Event("close", kind, msg) }}
		c.rec = func(kind, what, content string) {
			engine.RecordInternal(&notes, rep.Event, "close", kind, what, content)
		}
		tr, sec, err := w.projectTracker(b, c.record)
		if err == nil {
			c.tracker = tr
			c.newVCS = func(rc config.RepoConfig) (vcs.Provider, error) { return w.NewVCS(rc, sec) }
			err = c.run(ctx)
			done = c.doneList()
		}
		if err != nil {
			res = protocol.CloseResult{Error: redact(err.Error())}
		}
	}
	res.Notes = notes
	res.Done = done
	rep.Close()
	return res
}

type closer struct {
	job     protocol.CloseJob
	project *config.Project
	tracker tracker.Tracker
	newVCS  func(config.RepoConfig) (vcs.Provider, error)
	rec     func(kind, what, content string)
	redact  func(string) string
	event   func(kind, msg string)
	done    map[string]bool
	kept    bool
}

func (c *closer) record(kind, what, content string) {
	c.kept = true
	c.rec(kind, what, content)
}

func (c *closer) write(fn func() error) (kept bool, err error) {
	c.kept = false
	err = fn()
	return c.kept, err
}

func (c *closer) isDone(step string) bool {
	c.seed()
	return c.done[step]
}

func (c *closer) markDone(step string) {
	c.seed()
	c.done[step] = true
}

func (c *closer) seed() {
	if c.done != nil {
		return
	}
	c.done = map[string]bool{}
	for _, s := range c.job.Done {
		c.done[s] = true
	}
}

func (c *closer) doneList() []string {
	c.seed()
	var out []string
	for _, s := range []string{protocol.CloseStepTaskComment, protocol.CloseStepTransition, protocol.CloseStepPRComment, protocol.CloseStepPRClosed} {
		if c.done[s] {
			out = append(out, s)
		}
	}
	for _, s := range c.job.Done {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func (c *closer) run(ctx context.Context) error {
	run := c.job.Run
	var st protocol.RunState
	if len(run.State) > 0 {
		if err := json.Unmarshal(run.State, &st); err != nil {
			c.event(protocol.EventWarn, "close: could not read the run state ("+err.Error()+"); the task is treated as external and the PR is read from the run's URL")
		}
	}
	task := model.Task{Key: run.TaskKey, Internal: st.Task.Internal}
	var errs []error
	switch {
	case !c.project.HasTracker():
		c.event(protocol.EventInfo, "close: no tracker; nothing to update on the task")
	case task.IsInternal():
		c.event(protocol.EventInfo, "close: internal task; nothing to update in the tracker")
	case !tracker.OwnsTaskURL(c.project.Tracker, run.TaskURL):
		c.event(protocol.EventWarn, fmt.Sprintf("close: task %s (%s) is not in the project's current tracker; nothing to update on the task", run.TaskKey, run.TaskURL))
	default:
		tr := c.tracker
		if c.isDone(protocol.CloseStepTaskComment) {
			c.event(protocol.EventInfo, "close: comment on "+run.TaskKey+" already posted; skipped")
		} else if kept, err := c.write(func() error { return tr.Comment(ctx, run.TaskKey, c.taskComment()) }); err != nil {
			errs = append(errs, fmt.Errorf("comment on %s: %w", run.TaskKey, err))
			c.event(protocol.EventError, c.redact(fmt.Sprintf("close: comment on %s failed: %v", run.TaskKey, err)))
		} else {
			c.markDone(protocol.CloseStepTaskComment)
			if !kept {
				c.event(protocol.EventInfo, "close: commented on "+run.TaskKey)
			}
		}
		if to := c.project.Tracker.CloseTransition(); to != "" {
			if c.isDone(protocol.CloseStepTransition) {
				c.event(protocol.EventInfo, "close: transition closed on "+run.TaskKey+" already applied; skipped")
			} else if kept, err := c.write(func() error { return tr.Transition(ctx, run.TaskKey, to) }); err != nil {
				errs = append(errs, fmt.Errorf("transition %s to %q: %w", run.TaskKey, to, err))
				c.event(protocol.EventError, c.redact(fmt.Sprintf("close: transition of %s failed: %v", run.TaskKey, err)))
			} else {
				c.markDone(protocol.CloseStepTransition)
				if !kept {
					c.event(protocol.EventInfo, fmt.Sprintf("close: transition closed (%s) on %s", to, run.TaskKey))
				}
			}
		} else {
			c.event(protocol.EventInfo, "close: no `closed` transition configured; task status left as is")
		}
	}
	if err := c.closePR(ctx, st.PR); err != nil {
		errs = append(errs, err)
		c.event(protocol.EventError, c.redact("close: "+err.Error()))
	}
	return errors.Join(errs...)
}

func (c *closer) closePR(ctx context.Context, statePR *model.PullRequest) error {
	run := c.job.Run
	if !c.job.ClosePR || run.PRURL == "" {
		if run.PRURL != "" {
			c.event(protocol.EventInfo, "close: PR kept open (operator choice)")
		}
		return nil
	}
	repo, ok := c.project.Repo(run.Repo)
	if !ok || run.Repo == "" {
		c.event(protocol.EventWarn, fmt.Sprintf("close: repo %q not configured; PR %s left as is", run.Repo, run.PRURL))
		return nil
	}
	if c.isDone(protocol.CloseStepPRClosed) {
		c.event(protocol.EventInfo, "close: PR "+run.PRURL+" already closed; skipped")
		return nil
	}
	id := vcs.PRID(statePR, run.PRURL)
	if id == "" {
		c.event(protocol.EventWarn, "close: could not tell the PR number from "+run.PRURL+"; PR left as is")
		return nil
	}
	p, err := c.newVCS(*repo)
	if err != nil {
		return fmt.Errorf("code host: %w", err)
	}
	p = vcs.Guard(p, c.project.ExternalWrites, c.record)
	pr, err := p.GetPR(ctx, id)
	if err != nil {
		return fmt.Errorf("get PR %s: %w", run.PRURL, err)
	}
	if pr.Merged || (pr.State != "" && pr.State != model.PROpen) {
		c.event(protocol.EventInfo, fmt.Sprintf("close: PR %s already %s; left as is", run.PRURL, cmp.Or(pr.State, model.PRClosed)))
		c.markDone(protocol.CloseStepPRClosed)
		return nil
	}
	if c.isDone(protocol.CloseStepPRComment) {
		c.event(protocol.EventInfo, "close: comment on PR "+run.PRURL+" already posted; skipped")
	} else {
		kept, err := c.write(func() error { return p.Comment(ctx, pr, vcs.WithMarker(c.prComment())) })
		if err != nil {
			return fmt.Errorf("comment on PR %s: %w", run.PRURL, err)
		}
		c.markDone(protocol.CloseStepPRComment)
		if !kept {
			c.event(protocol.EventInfo, "close: commented on PR "+run.PRURL)
		}
	}
	if err := p.ClosePR(ctx, pr); err != nil {
		return fmt.Errorf("close PR %s: %w", run.PRURL, err)
	}
	c.markDone(protocol.CloseStepPRClosed)
	c.event(protocol.EventInfo, "close: PR closed "+run.PRURL)
	return nil
}

func (c *closer) taskComment() string {
	run := c.job.Run
	var b strings.Builder
	b.WriteString(c.headline())
	if cm := strings.TrimSpace(run.CloseComment); cm != "" {
		b.WriteString("\n\nReason: " + c.redact(cm))
	}
	if msg := strings.TrimSpace(run.Message); msg != "" {
		b.WriteString("\n\nError: " + c.redact(msg))
	}
	if run.PRURL != "" {
		b.WriteString("\n\nPR: " + run.PRURL)
	}
	return b.String()
}

func (c *closer) prComment() string {
	run := c.job.Run
	var b strings.Builder
	b.WriteString(c.headline() + " This PR will be closed.")
	if cm := strings.TrimSpace(run.CloseComment); cm != "" {
		b.WriteString("\n\nReason: " + c.redact(cm))
	}
	if msg := strings.TrimSpace(run.Message); msg != "" {
		b.WriteString("\n\nError: " + c.redact(msg))
	}
	return b.String()
}

func (c *closer) headline() string {
	run := c.job.Run
	if step := run.CurrentStep; step != "" && step != config.StepEnd {
		return fmt.Sprintf("drover run %s failed at %s and was closed by the operator.", run.ID, step)
	}
	return fmt.Sprintf("drover run %s failed and was closed by the operator.", run.ID)
}
