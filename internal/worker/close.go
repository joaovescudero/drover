package worker

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/engine"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/tracker"
	"github.com/joaovescudero/drover/internal/vcs"
)

// triggerClose starts a close pass in the background unless one is running.
func (w *Worker) triggerClose(ctx context.Context) {
	if w.draining() {
		return
	}
	if !w.closeBusy.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer w.closeBusy.Store(false)
		w.processClose(ctx)
	}()
}

func (w *Worker) closeIDs() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	ids := make([]string, 0, len(w.closing))
	for id := range w.closing {
		ids = append(ids, id)
	}
	return ids
}

func (w *Worker) setClosing(id string, on bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if on {
		w.closing[id] = true
	} else {
		delete(w.closing, id)
	}
}

// processClose claims the closed runs of the projects this worker owns and
// carries out their external part: comment on the task, `closed` transition,
// comment on and close the PR.
func (w *Worker) processClose(ctx context.Context) {
	var jobs []protocol.CloseJob
	if _, err := w.api.Do(ctx, "GET", "/api/worker/closes", nil, &jobs); err != nil {
		w.log.Warn("close claim failed", "err", err)
		if ctx.Err() == nil {
			w.errs.failErr("close_claim", "", "close claim failed: ", err, false)
		}
		return
	}
	w.errs.ok("close_claim", "")
	for _, j := range jobs {
		if j.Run != nil {
			w.processCloseJob(ctx, j)
		}
	}
}

func (w *Worker) processCloseJob(ctx context.Context, j protocol.CloseJob) {
	run := j.Run
	w.setClosing(run.ID, true)
	defer w.setClosing(run.ID, false)
	rep := newReporter(w.api, run.ID)
	redact := func(s string) string { return w.redactFor(run.Project, s) }
	rep.setRedact(redact)
	var notes []protocol.Note
	res := protocol.CloseResult{OK: true}
	done := j.Done // early errors report what the job carried, unchanged
	b := w.bundle(run.Project)
	if b == nil {
		res = protocol.CloseResult{Error: "project config not loaded on worker"}
	} else {
		c := &closer{job: j, project: &b.Project, redact: redact, event: func(kind, msg string) { rep.Event("close", kind, msg) }}
		c.rec = func(kind, what, content string) {
			notes = append(notes, protocol.Note{At: time.Now().UTC(), Step: "close", Kind: kind, What: what, Content: content})
			rep.Event("close", "internal", fmt.Sprintf("kept internal (%s): %s", kind, what))
		}
		sec, err := w.projectSecrets(b)
		if err == nil {
			c.newVCS = func(rc config.RepoConfig) (vcs.Provider, error) {
				f := w.NewVCS
				if f == nil {
					f = vcs.New
				}
				return f(rc, sec)
			}
			c.tracker, err = w.newTracker(b.Project.Tracker, sec)
		}
		if err == nil {
			err = c.run(ctx)
			done = c.doneList()
		}
		if err != nil {
			res = protocol.CloseResult{Error: redact(err.Error())}
		}
	}
	res.Notes = notes
	res.Done = done
	rep.Close() // events first, so they are recorded while the job is still ours
	// postResult retries temporary failures while the deferred
	// setClosing(false) keeps the run in the heartbeat (lease renewed), so the
	// done list is not lost and a later attempt does not repeat the writes.
	if err := w.postResult(ctx, "/api/worker/closes/"+run.ID+"/result", res); err != nil {
		// On a retry, a 409 may also mean an earlier attempt was stored
		// and only its response was lost.
		if isConflict(err) {
			w.log.Warn("close claim lost", "run", run.ID, "err", err)
			return
		}
		w.log.Warn("close result failed", "run", run.ID, "err", err)
		if ctx.Err() == nil {
			w.errs.failErr("close_result", "", "close result failed: ", err, false)
		}
		return
	}
	w.errs.ok("close_result", "")
	w.log.Info("close processed", "project", run.Project, "run", run.ID, "err", res.Error)
}

// closer does the external part of closing one failed run. Every write goes
// through the external_writes guards: blocked writes become notes (rec).
// Steps listed in job.Done (finished by an earlier attempt) are skipped; the
// steps finished now are added to done (a blocked write counts as finished).
type closer struct {
	job     protocol.CloseJob
	project *config.Project
	tracker tracker.Tracker // unguarded; run wraps it
	newVCS  func(config.RepoConfig) (vcs.Provider, error)
	rec     func(kind, what, content string)
	redact  func(string) string
	event   func(kind, msg string)
	done    map[string]bool // nil until first use; seeded from job.Done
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

// doneList is the finished steps (job.Done plus this attempt's), in step order.
func (c *closer) doneList() []string {
	c.seed()
	var out []string
	for _, s := range []string{protocol.CloseStepTaskComment, protocol.CloseStepTransition, protocol.CloseStepPRComment, protocol.CloseStepPRClosed} {
		if c.done[s] {
			out = append(out, s)
		}
	}
	for _, s := range c.job.Done { // unknown steps from a newer peer: keep them
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// run executes each step; a failing step does not stop the next ones. The
// returned error joins every API error.
func (c *closer) run(ctx context.Context) error {
	run := c.job.Run
	st, _ := engine.LoadState(run.State)
	var errs []error
	internal := strings.HasPrefix(run.TaskKey, "IN-") || (st != nil && st.Task.Internal)
	switch {
	case c.project.Tracker.Type == "" || c.project.Tracker.Type == "none":
		c.event("info", "close: no tracker; nothing to update on the task")
	case internal:
		c.event("info", "close: internal task; nothing to update in the tracker")
	default:
		tr := tracker.Guard(c.tracker, c.project.Tracker, c.project.ExternalWrites, c.rec)
		if c.isDone(protocol.CloseStepTaskComment) {
			c.event("info", "close: comment on "+run.TaskKey+" already posted; skipped")
		} else if err := tr.Comment(ctx, run.TaskKey, c.taskComment()); err != nil {
			errs = append(errs, fmt.Errorf("comment on %s: %w", run.TaskKey, err))
			c.event("error", c.redact(fmt.Sprintf("close: comment on %s failed: %v", run.TaskKey, err)))
		} else {
			c.markDone(protocol.CloseStepTaskComment)
			if c.project.ExternalWrites.Allow(config.WriteTaskComments) {
				c.event("info", "close: commented on "+run.TaskKey)
			}
		}
		if to := strings.TrimSpace(c.project.Tracker.Transitions["closed"]); to != "" {
			if c.isDone(protocol.CloseStepTransition) {
				c.event("info", "close: transition closed on "+run.TaskKey+" already applied; skipped")
			} else if err := tr.Transition(ctx, run.TaskKey, to); err != nil {
				errs = append(errs, fmt.Errorf("transition %s to %q: %w", run.TaskKey, to, err))
				c.event("error", c.redact(fmt.Sprintf("close: transition of %s failed: %v", run.TaskKey, err)))
			} else {
				c.markDone(protocol.CloseStepTransition)
				c.event("info", fmt.Sprintf("close: transition closed (%s) on %s", to, run.TaskKey))
			}
		} else {
			c.event("info", "close: no `closed` transition configured; task status left as is")
		}
	}
	if err := c.closePR(ctx, st); err != nil {
		errs = append(errs, err)
		c.event("error", c.redact("close: "+err.Error()))
	}
	return errors.Join(errs...)
}

// closePR comments on and closes the run's PR when the operator asked for it
// and the PR is still open.
func (c *closer) closePR(ctx context.Context, st *engine.State) error {
	run := c.job.Run
	if !c.job.ClosePR || run.PRURL == "" {
		if run.PRURL != "" {
			c.event("info", "close: PR kept open (operator choice)")
		}
		return nil
	}
	repo, ok := c.project.Repo(run.Repo)
	if !ok || run.Repo == "" {
		c.event("warn", fmt.Sprintf("close: repo %q not configured; PR %s left as is", run.Repo, run.PRURL))
		return nil
	}
	if c.isDone(protocol.CloseStepPRClosed) {
		c.event("info", "close: PR "+run.PRURL+" already closed; skipped")
		return nil
	}
	id := prID(st, run.PRURL)
	if id == "" {
		c.event("warn", "close: could not tell the PR number from "+run.PRURL+"; PR left as is")
		return nil
	}
	p, err := c.newVCS(*repo)
	if err != nil {
		return fmt.Errorf("code host: %w", err)
	}
	p = vcs.Guard(p, c.project.ExternalWrites, c.rec)
	pr, err := p.GetPR(ctx, id)
	if err != nil {
		return fmt.Errorf("get PR %s: %w", run.PRURL, err)
	}
	if pr.Merged || (pr.State != "" && pr.State != "open") {
		c.event("info", fmt.Sprintf("close: PR %s already %s; left as is", run.PRURL, nonEmptyStr(pr.State, "closed")))
		c.markDone(protocol.CloseStepPRClosed)
		return nil
	}
	if c.isDone(protocol.CloseStepPRComment) {
		c.event("info", "close: comment on PR "+run.PRURL+" already posted; skipped")
	} else {
		if err := p.Comment(ctx, pr, c.prComment()+"\n\n"+engine.Marker); err != nil {
			return fmt.Errorf("comment on PR %s: %w", run.PRURL, err)
		}
		c.markDone(protocol.CloseStepPRComment)
		if c.project.ExternalWrites.Allow(config.WritePRComments) {
			c.event("info", "close: commented on PR "+run.PRURL)
		}
	}
	if err := p.ClosePR(ctx, pr); err != nil {
		return fmt.Errorf("close PR %s: %w", run.PRURL, err)
	}
	c.markDone(protocol.CloseStepPRClosed)
	c.event("info", "close: PR closed "+run.PRURL)
	return nil
}

var prNumberRe = regexp.MustCompile(`/(?:pull|pulls|pull-requests|pullrequests)/(\d+)`)

// prID is the PR id stored in the run state, else the number in its URL.
func prID(st *engine.State, url string) string {
	if st != nil && st.PR != nil {
		if st.PR.ID != "" {
			return st.PR.ID
		}
		if st.PR.Number > 0 {
			return strconv.Itoa(st.PR.Number)
		}
	}
	if m := prNumberRe.FindStringSubmatch(url); m != nil {
		return m[1]
	}
	return ""
}

func nonEmptyStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// taskComment is the comment posted on the task (pt-BR, like the dashboard).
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

// prComment is the comment posted on the PR before closing it.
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
	if step := run.CurrentStep; step != "" && step != "end" {
		return fmt.Sprintf("drover run %s failed at %s and was closed by the operator.", run.ID, step)
	}
	return fmt.Sprintf("drover run %s failed and was closed by the operator.", run.ID)
}
