// Package engine executes a project workflow for one run on a worker host.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/attachments"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/tracker"
	"github.com/joaovescudero/drover/internal/vcs"
	"github.com/joaovescudero/drover/internal/workspace"
)

// DefaultMaxVisits caps how often a single step may run in one execution,
// protecting against infinite fix loops when max_visits is not set.
const DefaultMaxVisits = 15

// State is the persisted, resumable state of a run.
type State struct {
	Task   model.Task `json:"task"`
	Repo   string     `json:"repo"`
	Branch string     `json:"branch"`
	// Base is the branch this run moved to (an agent step with set_base, or
	// the PR retargeted on the host); "" = the workflow's/repo's base.
	Base   string             `json:"base,omitempty"`
	Dir    string             `json:"dir"`
	PR     *model.PullRequest `json:"pr,omitempty"`
	Cursor string             `json:"cursor"` // next step to run
	// InStep is the step that started but has not finished. A run resumed
	// there (worker restart, lease expiry) continues the same visit, so keys
	// derived from the visit (approval/ask decisions) stay valid.
	InStep   string                    `json:"in_step,omitempty"`
	Steps    map[string]map[string]any `json:"steps"`
	Visits   map[string]int            `json:"visits"`
	Vars     map[string]any            `json:"vars"`
	Sessions map[string]string         `json:"sessions"` // agent session per session_key (main, refine, review...)
	// SessionTotals is each agent session's running consumption, to turn the
	// running totals a resumed session reports into the call's share.
	SessionTotals map[string]agent.SessionTotal `json:"session_totals,omitempty"`
	Ask           *AskState                     `json:"ask,omitempty"`   // open question to the user, if any
	Spec          string                        `json:"spec,omitempty"`  // refined spec (task.update), survives task refreshes
	Notes         []Note                        `json:"notes,omitempty"` // writes kept internal by external_writes policy
	SeenComments  map[string]bool               `json:"seen_comments"`
	// Posted holds ask keys whose questions were already commented on the
	// tracker, so a resumed run does not post them again.
	Posted map[string]bool `json:"posted,omitempty"`
	// Review is the approval the run is waiting on (spec review gate or an
	// explicit approval step); nil when not waiting.
	Review *ReviewState `json:"review,omitempty"`
	// SpecFeedback is the user's "request changes" feedback, injected into
	// the prompt of FeedbackStep on its next visit and then cleared.
	SpecFeedback string    `json:"spec_feedback,omitempty"`
	FeedbackStep string    `json:"feedback_step,omitempty"`
	LastPushAt   time.Time `json:"last_push_at"`
	LastPushSHA  string    `json:"last_push_sha"`
	CostUSD      float64   `json:"cost_usd"`
	// Failure is the last failure routed by on_failure/on_blocked, exposed
	// to templates as {{.Failure.Step}}, {{.Failure.Error}} and
	// {{.Failure.Output}}: a fix step reached from several steps sees which
	// one failed and why, without guessing from per-step outputs.
	Failure *Failure `json:"failure,omitempty"`
}

// Failure is a routed step failure (see State.Failure).
type Failure struct {
	Step   string `json:"step"`
	Error  string `json:"error"`
	Output string `json:"output,omitempty"` // the step's `output` (shell tail), if any
}

// Note is content that would have gone to Jira/GitHub/Bitbucket but was
// kept inside drover by the project's external_writes policy.
type Note struct {
	At      time.Time `json:"at"`
	Step    string    `json:"step"`
	Kind    string    `json:"kind"`
	What    string    `json:"what"`
	Content string    `json:"content"`
}

// AskState is a pending question set shown in the dashboard/CLI.
type AskState struct {
	Key       string   `json:"key"`
	Message   string   `json:"message"`
	Questions []string `json:"questions"`
	// Items holds the same questions as Questions (same length and order),
	// structured so the dashboard can render why/options separately.
	Items []AskQuestion `json:"items,omitempty"`
}

// AskQuestion is one structured clarification question.
type AskQuestion struct {
	Question string   `json:"question"`
	Why      string   `json:"why,omitempty"`
	Options  []string `json:"options,omitempty"`
}

// ApplySpec makes the refined spec the task description the agents see,
// keeping the tracker's original text below it.
func (s *State) ApplySpec(original string) {
	if s.Spec == "" {
		s.Task.Description = original
		return
	}
	s.Task.Description = s.Spec + "\n\n---\n## Original task text\n" + original
}

// RefreshTask replaces the task with a fresh copy from the tracker, keeping
// what only drover knows (origin, refined spec).
func (s *State) RefreshTask(fresh model.Task) {
	if fresh.Origin == "" {
		fresh.Origin = s.Task.Origin
	}
	s.Task = fresh
	s.ApplySpec(fresh.Description)
}

// ResetForRetry prepares the state for a retry from step from ("@start" for
// the beginning, "" to just resume). Visits restart, so everything keyed by
// visit or tied to the previous attempt's decisions (posted asks, the
// pending review, "request changes" feedback) is dropped too.
func (s *State) ResetForRetry(from string) {
	switch from {
	case "":
		return
	case "@start":
		s.Cursor, s.Steps = "", map[string]map[string]any{}
	default:
		s.Cursor = from
	}
	s.Visits, s.InStep, s.Posted, s.Review = map[string]int{}, "", nil, nil
	s.SpecFeedback, s.FeedbackStep = "", ""
}

// Reporter connects the engine to the control plane.
type Reporter interface {
	Event(step, kind, msg string)
	Update(u protocol.RunUpdate) error
	Control(ctx context.Context) (protocol.Control, error)
}

// Engine runs one workflow instance.
type Engine struct {
	RunID    string
	Worker   string // this worker's name (health checks scoped by hosts)
	Bundle   *config.Bundle
	Project  *config.Project
	Workflow *config.Workflow
	State    *State

	Layout   workspace.Layout
	Env      *workspace.Env
	Secrets  *secrets.Resolver
	Tracker  tracker.Tracker
	Agent    agent.Runner
	Reporter Reporter
	// HostExtras are the worker's own skills (and their cache dir); with
	// external skill entries the first step fetches and installs them.
	HostExtras agent.Extras

	// calls holds agent usage records not yet accepted by the control plane;
	// save sends them with the next run update.
	calls []protocol.UsageRecord
	// Attachments downloads images referenced in prompts (nil: none available).
	Attachments attachments.Fetcher
	// QuotaGate reports whether the project's subscription reached an
	// ai.quota cap, and the message to show while it waits (nil: no gate).
	// Agent steps do not start while it is blocked.
	QuotaGate func() (blocked bool, msg string)
	// NewVCS builds code-host clients; defaults to vcs.New (tests inject fakes).
	NewVCS func(config.RepoConfig, *secrets.Resolver) (vcs.Provider, error)

	vcsCache map[string]vcs.Provider
	git      *workspace.Git
	curStep  string
	// hostSetupDone: host_setup already ensured in this Execute.
	hostSetupDone bool
	// skillsDone: external skill entries already ensured in this Execute.
	skillsDone bool
	guarded    bool
	resumed    bool   // the current step continues an interrupted visit
	jump       string // jump target chosen by the current step (overrides step.next)
	// warnedBase: a PR base the run cannot follow, already warned about.
	warnedBase string
}

// record keeps a blocked external write inside the run.
func (e *Engine) record(kind, what, content string) {
	e.State.Notes = append(e.State.Notes, Note{At: time.Now().UTC(), Step: e.curStep, Kind: kind, What: what, Content: content})
	e.Reporter.Event(e.curStep, "internal", fmt.Sprintf("kept internal (%s): %s", kind, what))
}

// applyPolicy wraps the tracker with the external_writes policy. Internal
// tasks never touch a tracker at all.
func (e *Engine) applyPolicy() {
	if e.guarded {
		return
	}
	e.guarded = true
	if e.State.Task.Internal {
		e.Tracker = tracker.Internal(e.State.Task, e.record)
		return
	}
	e.Tracker = tracker.Guard(e.Tracker, e.Project.Tracker, e.Project.ExternalWrites, e.record)
}

// ErrCancelled is returned when the run was cancelled from the control plane.
var ErrCancelled = errors.New("run cancelled")

// stepFailure is a non-exceptional failure (CI red, approval rejected) that
// routes to on_failure like any error.
type stepFailure struct {
	msg     string
	blocked bool
	env     bool // host environment broken: never routed to fix steps
}

func (e *stepFailure) Error() string { return e.msg }
func failf(format string, a ...any) error {
	return &stepFailure{msg: fmt.Sprintf(format, a...)}
}

// blockedf is the step failure of an agent that reported blocked; steps can
// route it separately with on_blocked.
func blockedf(format string, a ...any) error {
	return &stepFailure{msg: fmt.Sprintf(format, a...), blocked: true}
}

// transientRetries is how many times a step failing with a network error
// (DNS, connection refused/reset, timeouts, 5xx) is retried by default.
const transientRetries = 4

// retryBackoff is the base delay between step retries (attempt n waits n×).
var retryBackoff = 10 * time.Second

// isTransient reports network/server hiccups worth retrying: they are not a
// problem of the work, and must not route to on_failure fix steps.
func isTransient(err error) bool {
	if err == nil || errors.Is(err, ErrCancelled) {
		return false
	}
	var sf *stepFailure
	if errors.As(err, &sf) {
		return false
	}
	m := strings.ToLower(err.Error())
	for _, s := range transientPatterns {
		if strings.Contains(m, s) {
			return true
		}
	}
	// curl's TLS read/connect failing at the socket (not a certificate error).
	return (strings.Contains(m, "ssl_read") || strings.Contains(m, "ssl_connect")) && strings.Contains(m, "syscall")
}

// transientPatterns are lowercase fragments of network/server errors: Go's
// net/http ones and those git/curl print (git runs with LC_MESSAGES=C, see
// workspace.NewGit). Credential errors (401/403/404, "authentication
// failed"), a bare "unable to access" and server refusals ("[rejected]",
// "pre-receive hook declined") are deliberately absent.
var transientPatterns = []string{
	"no such host", "connection refused", "connection reset", "i/o timeout",
	"tls handshake timeout", "network is unreachable", "network is down", "http 502", "http 503", "http 504",
	"context deadline exceeded (client.timeout", "temporary failure in name resolution",
	// git / curl
	"rpc failed", "the remote end hung up unexpectedly", "unexpected disconnect while reading sideband packet",
	"recv failure", "send failure", "connection timed out", "operation timed out", "could not resolve host",
	"failed to connect to", "early eof", "connection closed",
	"the requested url returned error: 502", "the requested url returned error: 503",
	"the requested url returned error: 504", "gnutls_handshake",
}

func isBlocked(err error) bool {
	var sf *stepFailure
	return errors.As(err, &sf) && sf.blocked
}

// IsStepFailure reports whether err (or anything it wraps) is an expected
// failure of the work itself (CI red, rejection, blocked agent, timeouts,
// explicit jump to fail) rather than an unexpected error of drover.
func IsStepFailure(err error) bool {
	var sf *stepFailure
	return errors.As(err, &sf)
}

// StepError is the error Execute returns when a step fails the run. It
// carries which step failed so callers can classify and report it.
type StepError struct {
	StepID   string
	StepType string
	Err      error
}

func (e *StepError) Error() string { return fmt.Sprintf("step %s: %v", e.StepID, e.Err) }
func (e *StepError) Unwrap() error { return e.Err }

// NewState initializes state for a fresh run.
func NewState(task model.Task, repo string) *State {
	return &State{Task: task, Repo: repo, Steps: map[string]map[string]any{},
		Visits: map[string]int{}, Vars: map[string]any{}, SeenComments: map[string]bool{}, Sessions: map[string]string{}}
}

// LoadState decodes persisted state (nil/empty -> nil).
func LoadState(raw json.RawMessage) (*State, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var s State
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	if s.Steps == nil {
		s.Steps = map[string]map[string]any{}
	}
	if s.Visits == nil {
		s.Visits = map[string]int{}
	}
	if s.Vars == nil {
		s.Vars = map[string]any{}
	}
	if s.SeenComments == nil {
		s.SeenComments = map[string]bool{}
	}
	if s.Sessions == nil {
		s.Sessions = map[string]string{}
	}
	for k, v := range s.Steps {
		s.Steps[k] = fixNums(v).(map[string]any)
	}
	return &s, nil
}

// Execute runs from State.Cursor until the workflow ends. It returns the final
// status (succeeded/failed/cancelled) and an error describing failures.
func (e *Engine) Execute(ctx context.Context) (string, error) {
	wf := e.Workflow
	st := e.State
	e.applyPolicy()
	for k, v := range wf.Vars {
		if _, ok := st.Vars[k]; !ok {
			st.Vars[k] = v
		}
	}
	idx := 0
	if st.Cursor != "" {
		if idx = wf.StepIndex(st.Cursor); idx < 0 {
			return protocol.StatusFailed, fmt.Errorf("resume step %q no longer exists in workflow", st.Cursor)
		}
	}
	var lastErr error // last routed failure, reported if the workflow jumps to fail
	for idx < len(wf.Steps) {
		if err := e.checkCancelled(ctx); err != nil {
			return protocol.StatusCancelled, err
		}
		step := wf.Steps[idx]
		st.Cursor = step.ID
		e.curStep = step.ID
		next, err := e.runStep(ctx, step)
		if errors.Is(err, ErrCancelled) || ctx.Err() != nil {
			return protocol.StatusCancelled, ErrCancelled
		}
		if err != nil {
			if isTransient(err) && !step.ContinueOnError && step.OnFailure != "end" {
				// Still a network/server error after the retries: the
				// environment is broken, not the work. Never route it to
				// on_failure fix steps (they have nothing to fix and would
				// burn the loop's max_visits); stop resumable at this step. Best-effort
				// steps (continue_on_error, on_failure: end) tolerate the failure and keep going.
				msg := err.Error()
				if e.Secrets != nil {
					msg = e.Secrets.Redact(msg)
				}
				err = envf("network/remote server unavailable in step %s (retried %d times); the run can be resumed at this step: %s",
					step.ID, max(step.Retries, transientRetries), msg)
			}
			e.Reporter.Event(step.ID, "error", err.Error())
			switch {
			case isEnvFailure(err):
				st.Cursor = step.ID
				e.save(protocol.StatusFailed, step.ID, "", err.Error())
				return protocol.StatusFailed, &StepError{StepID: step.ID, StepType: step.Type, Err: err}
			case step.OnBlocked != "" && isBlocked(err):
				next = step.OnBlocked
				lastErr = err
				e.recordFailure(step.ID, err)
			case step.OnFailure == "end":
				return e.finish(protocol.StatusSucceeded, "")
			case step.OnFailure == "fail" || (step.OnFailure == "" && !step.ContinueOnError):
				st.Cursor = step.ID
				e.save(protocol.StatusFailed, step.ID, "", err.Error())
				return protocol.StatusFailed, &StepError{StepID: step.ID, StepType: step.Type, Err: err}
			case step.OnFailure != "":
				next = step.OnFailure
				lastErr = err
				e.recordFailure(step.ID, err)
			default: // continue_on_error
				next = ""
			}
		}
		switch next {
		case "":
			idx++
		case "end":
			idx = len(wf.Steps)
		case "fail":
			msg := "jumped to fail"
			if lastErr != nil {
				msg += ": " + lastErr.Error()
			}
			e.save(protocol.StatusFailed, step.ID, "", "workflow "+msg)
			return protocol.StatusFailed, &StepError{StepID: step.ID, StepType: step.Type, Err: failf("%s", msg)}
		default:
			idx = wf.StepIndex(next)
		}
		if idx < len(wf.Steps) {
			st.Cursor = wf.Steps[idx].ID
		} else {
			st.Cursor = "end"
		}
		e.save(protocol.StatusRunning, st.Cursor, "", "")
	}
	return e.finish(protocol.StatusSucceeded, "")
}

func (e *Engine) finish(status, msg string) (string, error) {
	e.State.Cursor = "end"
	e.save(status, "end", "", msg)
	return status, nil
}

// runStep evaluates `when`, enforces loop limits and retries, executes the
// step and stores its output. It returns the explicit jump target (or "").
func (e *Engine) runStep(ctx context.Context, step config.Step) (string, error) {
	st := e.State
	if step.When != "" {
		v, err := render(step.ID+".when", step.When, e.data())
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(v) != "true" {
			e.Reporter.Event(step.ID, "step", "skipped (when = "+strings.TrimSpace(v)+")")
			return "", nil
		}
	}
	resumed := st.InStep == step.ID && st.Visits[step.ID] > 0
	e.resumed, e.jump = resumed, ""
	if !resumed {
		st.Visits[step.ID]++
	}
	st.InStep = step.ID
	limit := step.MaxVisits
	if limit == 0 {
		limit = DefaultMaxVisits
	}
	if st.Visits[step.ID] > limit {
		return "", fmt.Errorf("loop limit: step %s ran %d times (max_visits=%d)", step.ID, st.Visits[step.ID]-1, limit)
	}
	name := step.Name
	if name == "" {
		name = step.Type
	}
	how := ""
	if resumed {
		how = ", resumed"
	}
	e.Reporter.Event(step.ID, "step", fmt.Sprintf("▶ %s (visit %d%s)", name, st.Visits[step.ID], how))
	e.save(protocol.StatusRunning, step.ID, "", "")

	if step.Type == "agent" {
		if err := e.waitQuotaGate(ctx, step); err != nil {
			if !errors.Is(err, ErrCancelled) && ctx.Err() == nil {
				st.InStep = ""
			}
			return "", err
		}
	}
	if err := e.ensureHostSetup(ctx, step.ID); err != nil {
		if !errors.Is(err, ErrCancelled) && ctx.Err() == nil {
			st.InStep = ""
		}
		return "", err
	}
	if err := e.ensureSkills(ctx, step.ID); err != nil {
		if !errors.Is(err, ErrCancelled) && ctx.Err() == nil {
			st.InStep = ""
		}
		return "", err
	}
	release, err := e.healthGuard(ctx, step)
	if err != nil {
		if !errors.Is(err, ErrCancelled) && ctx.Err() == nil {
			st.InStep = ""
		}
		return "", err
	}
	defer release()

	with, err := e.renderWith(step)
	if err != nil {
		return "", err
	}
	run := func() (map[string]any, error) {
		// Agent steps apply the timeout per agent execution (Request.Timeout),
		// so waiting for a free agent slot on the host does not consume it.
		if step.Timeout <= 0 || step.Type == "agent" {
			return e.dispatch(ctx, step, with)
		}
		sctx, cancel := context.WithTimeout(ctx, step.Timeout.D())
		defer cancel()
		out, err := e.dispatch(sctx, step, with)
		if err != nil && sctx.Err() == context.DeadlineExceeded && ctx.Err() == nil &&
			!IsStepFailure(err) && !agent.IsQuota(err) && !errors.Is(err, ErrCancelled) {
			// A step that ran out of time failed the work, not drover.
			err = failf("step %s timed out after %s: %v", step.ID, step.Timeout.D(), err)
		}
		return out, err
	}
	var out map[string]any
	quota := quotaWait{}
	for attempt := 0; ; attempt++ {
		out, err = run()
		if qe, ok := agent.AsQuota(err); ok && ctx.Err() == nil {
			// Exhausted subscription quota: wait for the window to reset and
			// run the same attempt again (retries are not consumed).
			if err = e.waitQuota(ctx, step, qe, &quota); err != nil {
				break
			}
			attempt--
			continue
		}
		quota.hits = 0
		var sf *stepFailure
		limit := step.Retries
		if isTransient(err) && limit < transientRetries {
			limit = transientRetries // network outages are retried even without `retries`
		}
		if err == nil || errors.As(err, &sf) || attempt >= limit || ctx.Err() != nil {
			break
		}
		e.Reporter.Event(step.ID, "warn", fmt.Sprintf("attempt %d failed: %v — retrying", attempt+1, err))
		select {
		case <-time.After(time.Duration(attempt+1) * retryBackoff):
		case <-ctx.Done():
		}
	}
	if out == nil {
		out = map[string]any{}
	}
	out["ok"] = err == nil
	if err != nil {
		out["error"] = err.Error()
	}
	st.Steps[step.ID] = normalize(out).(map[string]any)
	if !errors.Is(err, ErrCancelled) && ctx.Err() == nil {
		st.InStep = "" // interrupted steps keep InStep so the resume continues this visit
	}
	if err != nil {
		return "", err
	}
	e.Reporter.Event(step.ID, "step", "✔ done")
	if j := e.jump; j != "" {
		e.jump = ""
		return j, nil
	}
	return step.Next, nil
}

// Quota waits (see waitQuota). Vars so tests can shorten them.
var (
	quotaMargin      = 2 * time.Minute  // added after the reported reset
	quotaDefaultWait = 30 * time.Minute // when the reset time is unknown or past
	quotaMaxWait     = 8 * time.Hour    // total wait per step before giving up
	quotaMaxHits     = 3                // consecutive exhaustions waited per step
	quotaPoll        = 30 * time.Second // how often cancellation is checked
)

// quotaWait accumulates a step's quota waits across attempts.
type quotaWait struct {
	hits   int
	waited time.Duration
}

// waitQuota sleeps until the agent's quota window resets (plus a margin),
// shown as waiting_for=quota, checking the control plane for cancellation.
// No agent slot is held meanwhile. Past quotaMaxWait in total, or after
// quotaMaxHits consecutive exhaustions, it returns a step failure: the run
// fails as a task failure, never as a drover error.
func (e *Engine) waitQuota(ctx context.Context, step config.Step, qe *agent.QuotaError, q *quotaWait) error {
	q.hits++
	if q.hits > quotaMaxHits {
		return failf("Claude quota exhausted %d times in a row; giving up: %v", q.hits, qe)
	}
	d := quotaDefaultWait
	if !qe.ResetsAt.IsZero() {
		if until := time.Until(qe.ResetsAt); until > 0 {
			d = until + quotaMargin
		}
	}
	until := time.Now().Add(d)
	if q.waited+d > quotaMaxWait {
		return failf("Claude quota exhausted; reset at %s exceeds the maximum wait of %s: %v",
			until.Format(time.RFC3339), quotaMaxWait, qe)
	}
	msg := fmt.Sprintf("Claude quota exhausted; waiting for reset at %s", until.Format(time.RFC3339))
	e.Reporter.Event(step.ID, "warn", msg+" ("+qe.Error()+")")
	e.save(protocol.StatusRunning, step.ID, "quota", msg)
	start := time.Now()
	for {
		if err := e.checkCancelled(ctx); err != nil {
			return err
		}
		left := time.Until(until)
		if left <= 0 {
			break
		}
		select {
		case <-ctx.Done():
			return ErrCancelled
		case <-time.After(min(left, quotaPoll)):
		}
	}
	q.waited += time.Since(start)
	e.Reporter.Event(step.ID, "info", "Claude quota: retrying")
	e.save(protocol.StatusRunning, step.ID, "", "")
	return nil
}

// waitQuotaGate holds an agent step while the subscription is over an
// ai.quota cap (waiting_for=quota), re-evaluating every quotaPoll and
// checking for cancellation. Unlike waitQuota it has no total limit: a
// 7-day window may take days to reset. An agent call already running is
// never interrupted; only the next one waits.
func (e *Engine) waitQuotaGate(ctx context.Context, step config.Step) error {
	if e.QuotaGate == nil {
		return nil
	}
	blocked, msg := e.QuotaGate()
	if !blocked {
		return nil
	}
	e.Reporter.Event(step.ID, "warn", msg)
	e.save(protocol.StatusRunning, step.ID, "quota", msg)
	for {
		if err := e.checkCancelled(ctx); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ErrCancelled
		case <-time.After(quotaPoll):
		}
		b, m := e.QuotaGate()
		if !b {
			break
		}
		if m != msg {
			msg = m
			e.save(protocol.StatusRunning, step.ID, "quota", msg)
		}
	}
	e.Reporter.Event(step.ID, "info", "configured quota available again: continuing")
	e.save(protocol.StatusRunning, step.ID, "", "")
	return nil
}

// renderWith templates every string in step.with (recursively), except
// prompt bodies which are rendered by the agent step itself.
func (e *Engine) renderWith(step config.Step) (map[string]any, error) {
	data := e.data()
	var walk func(path string, v any) (any, error)
	walk = func(path string, v any) (any, error) {
		switch x := v.(type) {
		case string:
			return render(step.ID+"."+path, x, data)
		case map[string]any:
			m := make(map[string]any, len(x))
			for k, val := range x {
				r, err := walk(path+"."+k, val)
				if err != nil {
					return nil, err
				}
				m[k] = r
			}
			return m, nil
		case []any:
			l := make([]any, len(x))
			for i, val := range x {
				r, err := walk(fmt.Sprintf("%s[%d]", path, i), val)
				if err != nil {
					return nil, err
				}
				l[i] = r
			}
			return l, nil
		}
		return v, nil
	}
	out := map[string]any{}
	for k, v := range step.With {
		if k == "prompt" { // rendered by the agent step (same as prompt_file)
			out[k] = v
			continue
		}
		r, err := walk(k, v)
		if err != nil {
			return nil, err
		}
		out[k] = r
	}
	return out, nil
}

// data is the template context available to every step. Built-in objects
// (Task, Repo, PR, Project) use Go field names ({{.Task.Key}}, {{.PR.URL}},
// {{.Repo.Commands.test}}); step outputs use their own lowercase keys
// ({{.Steps.review.count}}).
func (e *Engine) data() map[string]any {
	st := e.State
	var repo config.RepoConfig
	if r, ok := e.Project.Repo(st.Repo); ok {
		repo = *r
		// Prompts say {{.Repo.BaseBranch}}: show the base this run is on.
		repo.BaseBranch = e.runBase(nil, repo.BaseBranch)
	}
	var pr model.PullRequest
	if st.PR != nil {
		pr = *st.PR
	}
	return map[string]any{
		"Run":     map[string]any{"ID": e.RunID},
		"Project": map[string]any{"ID": e.Project.ID, "Name": e.Project.Name},
		"Task":    st.Task,
		"Repo":    repo,
		"Branch":  st.Branch,
		"Dir":     st.Dir,
		"PR":      pr,
		"Steps":   st.Steps,
		"Vars":    st.Vars,
		"Git":     map[string]any{"SHA": st.LastPushSHA},
		"Failure": failureData(st.Failure),
	}
}

func (e *Engine) recordFailure(stepID string, err error) {
	out, _ := e.State.Steps[stepID]["output"].(string)
	e.State.Failure = &Failure{Step: stepID, Error: err.Error(), Output: out}
}

// failureData is State.Failure for templates: always a map, so
// {{.Failure.Error}} renders empty instead of failing when nothing failed.
func failureData(f *Failure) map[string]any {
	if f == nil {
		return map[string]any{"Step": "", "Error": "", "Output": ""}
	}
	return map[string]any{"Step": f.Step, "Error": f.Error, "Output": f.Output}
}

func (e *Engine) save(status, step, waiting, msg string) {
	st := e.State
	raw, _ := json.Marshal(st)
	u := protocol.RunUpdate{Status: status, CurrentStep: step, WaitingFor: waiting, Message: msg,
		Repo: st.Repo, Branch: st.Branch, CostUSD: st.CostUSD, State: raw, Calls: e.calls}
	if st.PR != nil {
		u.PRURL = st.PR.URL
	}
	if err := e.Reporter.Update(u); err != nil {
		e.Reporter.Event(step, "warn", "state sync failed: "+err.Error())
		return
	}
	e.calls = nil
}

func (e *Engine) checkCancelled(ctx context.Context) error {
	if ctx.Err() != nil {
		return ErrCancelled
	}
	c, err := e.Reporter.Control(ctx)
	if err == nil && c.Cancelled {
		return ErrCancelled
	}
	return nil
}

// sleep waits d or until cancellation (checked against the control plane).
func (e *Engine) sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-time.After(d):
	case <-ctx.Done():
		return ErrCancelled
	}
	return e.checkCancelled(ctx)
}

// vcs returns the provider for the run's repo.
func (e *Engine) vcs() (vcs.Provider, *config.RepoConfig, error) {
	repo, ok := e.Project.Repo(e.State.Repo)
	if !ok {
		return nil, nil, fmt.Errorf("run has no repo selected (repo %q)", e.State.Repo)
	}
	if e.vcsCache == nil {
		e.vcsCache = map[string]vcs.Provider{}
	}
	if p, ok := e.vcsCache[repo.Name]; ok {
		return p, repo, nil
	}
	factory := e.NewVCS
	if factory == nil {
		factory = vcs.New
	}
	p, err := factory(*repo, e.Secrets)
	if err != nil {
		return nil, nil, err
	}
	p = vcs.Guard(p, e.Project.ExternalWrites, e.record)
	e.vcsCache[repo.Name] = p
	return p, repo, nil
}

// RouteRepo picks the repo for a task using match rules.
func RouteRepo(p *config.Project, t model.Task) string {
	var def string
	for _, r := range p.Repos {
		m := r.Match
		if m.Default && def == "" {
			def = r.Name
		}
		if anyEqualFold(m.Labels, t.Labels) || anyEqualFold(m.Components, t.Components) {
			return r.Name
		}
		if m.TitleRegex != "" && mustMatch(m.TitleRegex, t.Title) {
			return r.Name
		}
	}
	return def
}

func mustMatch(re, s string) bool {
	ok, _ := regexp.MatchString(re, s)
	return ok
}

func anyEqualFold(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if strings.EqualFold(x, y) {
				return true
			}
		}
	}
	return false
}
