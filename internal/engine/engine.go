package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/attachments"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/httpapi"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/tracker"
	"github.com/joaovescudero/drover/internal/vcs"
	"github.com/joaovescudero/drover/internal/workspace"
)

const DefaultMaxVisits = 15

type State struct {
	protocol.RunState
	Repo          string                        `json:"repo"`
	Branch        string                        `json:"branch"`
	Base          string                        `json:"base,omitempty"`
	CheckoutBase  string                        `json:"checkout_base,omitempty"`
	Dir           string                        `json:"dir"`
	Cursor        string                        `json:"cursor"`
	InStep        string                        `json:"in_step,omitempty"`
	Steps         map[string]map[string]any     `json:"steps"`
	Vars          map[string]any                `json:"vars"`
	Sessions      map[string]string             `json:"sessions"`
	SessionTotals map[string]agent.SessionTotal `json:"session_totals,omitempty"`
	Spec          string                        `json:"spec,omitempty"`
	SeenComments  map[string]bool               `json:"seen_comments"`
	Posted        map[string]bool               `json:"posted,omitempty"`
	SpecFeedback  string                        `json:"spec_feedback,omitempty"`
	FeedbackStep  string                        `json:"feedback_step,omitempty"`
	LastPushAt    time.Time                     `json:"last_push_at"`
	LastPushSHA   string                        `json:"last_push_sha"`
	CostUSD       float64                       `json:"cost_usd"`
	Failure       *Failure                      `json:"failure,omitempty"`
}

type Failure struct {
	Step   string `json:"step"`
	Error  string `json:"error"`
	Output string `json:"output,omitempty"`
}

func (s *State) applySpec(original string) {
	if s.Spec == "" {
		s.Task.Description = original
		return
	}
	s.Task.Description = s.Spec + originalSep + original
}

func (s *State) RefreshTask(fresh model.Task) {
	if fresh.Origin == "" {
		fresh.Origin = s.Task.Origin
	}
	original := fresh.Description
	if s.Spec != "" {
		original = tracker.OriginalDescription(original)
	}
	s.Task = fresh
	s.applySpec(original)
}

func (s *State) ResetForRetry(from string) {
	switch from {
	case "":
		return
	case protocol.StepStart:
		s.Cursor, s.Steps = "", map[string]map[string]any{}
	default:
		s.Cursor = from
	}
	s.Visits, s.InStep, s.Posted, s.Review = map[string]int{}, "", nil, nil
	s.SpecFeedback, s.FeedbackStep = "", ""
}

type Reporter interface {
	Event(step, kind, msg string)
	Update(u protocol.RunUpdate) error
	Control(ctx context.Context) (protocol.Control, error)
	ProposeQueue(ctx context.Context, snap protocol.QueueSnapshot) (string, error)
}

type Engine struct {
	RunID    string
	Worker   string
	Bundle   *config.Bundle
	Workflow *config.Workflow
	State    *State

	Layout     workspace.Layout
	Env        *workspace.Env
	Secrets    *secrets.Resolver
	Tracker    tracker.Tracker
	Agent      agent.Runner
	Reporter   Reporter
	HostExtras agent.Extras

	calls       []protocol.UsageRecord
	Attachments attachments.Fetcher
	QuotaGate   func() (blocked bool, msg string)
	NewVCS      func(config.RepoConfig, *secrets.Resolver) (vcs.Provider, error)

	vcsCache      map[string]vcs.Provider
	git           *workspace.Git
	curStep       string
	hostSetupDone bool
	skillsDone    bool
	guarded       bool
	resumed       bool
	jump          string
	warnedBase    string
}

func (e *Engine) record(kind, what, content string) {
	RecordInternal(&e.State.Notes, e.Reporter.Event, e.curStep, kind, what, content)
}

func RecordInternal(notes *[]protocol.Note, event func(step, kind, msg string), step, kind, what, content string) {
	*notes = append(*notes, protocol.Note{At: time.Now().UTC(), Step: step, Kind: kind, What: what, Content: content})
	event(step, protocol.EventInternal, fmt.Sprintf("kept internal (%s): %s", kind, what))
}

func (e *Engine) applyPolicy() {
	if e.guarded {
		return
	}
	e.guarded = true
	if e.State.Task.IsInternal() {
		e.Tracker = tracker.Internal(e.State.Task, e.record)
		return
	}
	e.Tracker = tracker.Guard(e.Tracker, e.Bundle.Project.ExternalWrites, e.record)
}

var ErrCancelled = errors.New("run cancelled")

type stepFailure struct {
	err     error
	blocked bool
	env     bool
}

func (e *stepFailure) Error() string { return e.err.Error() }
func (e *stepFailure) Unwrap() error { return e.err }

type loopLimitError struct {
	step          string
	visits, limit int
}

func (e *loopLimitError) Error() string {
	return fmt.Sprintf("loop limit: step %s ran %d times (max_visits=%d)", e.step, e.visits, e.limit)
}

func isLoopLimit(err error) bool {
	var ll *loopLimitError
	return errors.As(err, &ll)
}

func failf(format string, a ...any) error {
	return &stepFailure{err: fmt.Errorf(format, a...)}
}

func blockedf(format string, a ...any) error {
	return &stepFailure{err: fmt.Errorf(format, a...), blocked: true}
}

const transientRetries = 4

var retryBackoff = 10 * time.Second

func isTransient(err error) bool {
	if err == nil || errors.Is(err, ErrCancelled) {
		return false
	}
	var sf *stepFailure
	if errors.As(err, &sf) {
		return false
	}
	if ae, ok := errors.AsType[*httpapi.APIError](err); ok {
		return ae.Status >= http.StatusBadGateway && ae.Status <= http.StatusGatewayTimeout
	}
	if httpapi.IsNetwork(err) {
		return true
	}
	m := strings.ToLower(err.Error())
	for _, s := range transientPatterns {
		if strings.Contains(m, s) {
			return true
		}
	}
	return (strings.Contains(m, "ssl_read") || strings.Contains(m, "ssl_connect")) && strings.Contains(m, "syscall")
}

var transientPatterns = []string{
	"connection reset", "network is unreachable", "network is down", "temporary failure in name resolution",
	"http 502", "http 503", "http 504",
	"rpc failed", "the remote end hung up unexpectedly", "unexpected disconnect while reading sideband packet",
	"recv failure", "send failure", "connection timed out", "operation timed out", "could not resolve host",
	"failed to connect to", "early eof", "connection closed",
	"the requested url returned error: 502", "the requested url returned error: 503",
	"the requested url returned error: 504", "gnutls_handshake",
	"no such host", "connection refused", "i/o timeout", "client.timeout",
}

func isBlocked(err error) bool {
	var sf *stepFailure
	return errors.As(err, &sf) && sf.blocked
}

func IsStepFailure(err error) bool {
	var sf *stepFailure
	return errors.As(err, &sf)
}

type StepError struct {
	StepID   string
	StepType string
	Err      error
}

func (e *StepError) Error() string { return StepErrorPrefix(e.StepID) + e.Err.Error() }
func (e *StepError) Unwrap() error { return e.Err }

func StepErrorPrefix(stepID string) string { return "step " + stepID + ": " }

func NewState(task model.Task, repo string) *State {
	s := &State{Task: task, Repo: repo}
	s.initMaps()
	return s
}

func (s *State) initMaps() {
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
}

func LoadState(raw json.RawMessage) (*State, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var s State
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	s.initMaps()
	for k, v := range s.Steps {
		s.Steps[k] = fixNums(v).(map[string]any)
	}
	return &s, nil
}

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
			return model.StatusFailed, fmt.Errorf("resume step %q no longer exists in workflow", st.Cursor)
		}
	}
	var lastErr error
	for idx < len(wf.Steps) {
		if err := e.checkCancelled(ctx); err != nil {
			return model.StatusCancelled, err
		}
		step := wf.Steps[idx]
		st.Cursor = step.ID
		e.curStep = step.ID
		next, err := e.runStep(ctx, step)
		if errors.Is(err, ErrCancelled) || ctx.Err() != nil {
			return model.StatusCancelled, ErrCancelled
		}
		if err != nil {
			if isTransient(err) && !step.ContinueOnError && step.OnFailure != config.StepEnd {
				err = envf("network/remote server unavailable in step %s (retried %d times); the run can be resumed at this step: %s",
					step.ID, retryLimit(step, err), e.Secrets.Redact(err.Error()))
			}
			e.Reporter.Event(step.ID, protocol.EventError, err.Error())
			switch {
			case isEnvFailure(err) || isLoopLimit(err):
				st.Cursor = step.ID
				e.save(model.StatusFailed, step.ID, "", err.Error())
				return model.StatusFailed, &StepError{StepID: step.ID, StepType: step.Type, Err: err}
			case step.OnBlocked != "" && isBlocked(err):
				next = step.OnBlocked
				lastErr = err
				e.recordFailure(step.ID, err)
			case step.OnFailure == config.StepEnd:
				return e.finish(model.StatusSucceeded, "")
			case step.OnFailure == config.StepFail || (step.OnFailure == "" && !step.ContinueOnError):
				st.Cursor = step.ID
				e.save(model.StatusFailed, step.ID, "", err.Error())
				return model.StatusFailed, &StepError{StepID: step.ID, StepType: step.Type, Err: err}
			case step.OnFailure != "":
				next = step.OnFailure
				lastErr = err
				e.recordFailure(step.ID, err)
			default:
				next = ""
			}
		}
		switch next {
		case "":
			idx++
		case config.StepEnd:
			idx = len(wf.Steps)
		case config.StepFail:
			msg := "jumped to fail"
			if lastErr != nil {
				msg += ": " + lastErr.Error()
			}
			e.save(model.StatusFailed, step.ID, "", "workflow "+msg)
			return model.StatusFailed, &StepError{StepID: step.ID, StepType: step.Type, Err: failf("%s", msg)}
		default:
			if idx = wf.StepIndex(next); idx < 0 {
				err := fmt.Errorf("step %s jumps to %q, which does not exist in the workflow", step.ID, next)
				e.save(model.StatusFailed, step.ID, "", err.Error())
				return model.StatusFailed, &StepError{StepID: step.ID, StepType: step.Type, Err: err}
			}
		}
		if idx < len(wf.Steps) {
			st.Cursor = wf.Steps[idx].ID
		} else {
			st.Cursor = config.StepEnd
		}
		e.save(model.StatusRunning, st.Cursor, "", "")
	}
	return e.finish(model.StatusSucceeded, "")
}

func (e *Engine) finish(status, msg string) (string, error) {
	e.State.Cursor = config.StepEnd
	e.save(status, config.StepEnd, "", msg)
	return status, nil
}

func (e *Engine) runStep(ctx context.Context, step config.Step) (string, error) {
	st := e.State
	if step.When != "" {
		v, err := render(step.ID+".when", step.When, e.data())
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(v) != "true" {
			e.Reporter.Event(step.ID, protocol.EventStep, "skipped (when = "+strings.TrimSpace(v)+")")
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
		return "", &loopLimitError{step: step.ID, visits: st.Visits[step.ID] - 1, limit: limit}
	}
	name := step.Name
	if name == "" {
		name = step.Type
	}
	how := ""
	if resumed {
		how = ", resumed"
	}
	e.Reporter.Event(step.ID, protocol.EventStep, fmt.Sprintf("▶ %s (visit %d%s)", name, st.Visits[step.ID], how))
	e.save(model.StatusRunning, step.ID, "", "")

	next, err := e.runVisit(ctx, step)
	if !errors.Is(err, ErrCancelled) && ctx.Err() == nil {
		st.InStep = ""
	}
	return next, err
}

func (e *Engine) runVisit(ctx context.Context, step config.Step) (string, error) {
	kind := stepKinds[step.Type]
	if kind.agent {
		if err := e.waitQuotaGate(ctx, step); err != nil {
			return "", err
		}
	}
	if err := e.ensureHostSetup(ctx, step.ID); err != nil {
		return "", err
	}
	if err := e.ensureSkills(ctx, step.ID); err != nil {
		return "", err
	}
	release, err := e.healthGuard(ctx, step)
	if err != nil {
		return "", err
	}
	defer release()

	with, err := e.renderWith(step)
	if err != nil {
		return "", err
	}
	run := func() (map[string]any, error) {
		if step.Timeout <= 0 || kind.agent {
			return e.dispatch(ctx, step, with)
		}
		sctx, cancel := context.WithTimeout(ctx, step.Timeout.D())
		defer cancel()
		out, err := e.dispatch(sctx, step, with)
		if err != nil && sctx.Err() == context.DeadlineExceeded && ctx.Err() == nil &&
			!IsStepFailure(err) && !errors.Is(err, ErrCancelled) {
			err = failf("step %s timed out after %s: %v", step.ID, step.Timeout.D(), err)
		}
		return out, err
	}
	var out map[string]any
	quota := quotaWait{}
	for attempt := 0; ; attempt++ {
		out, err = run()
		if qe, ok := errors.AsType[*agent.QuotaError](err); ok && ctx.Err() == nil {
			if err = e.waitQuota(ctx, step, qe, &quota); err != nil {
				break
			}
			attempt--
			continue
		}
		quota.hits = 0
		var sf *stepFailure
		if err == nil || errors.As(err, &sf) || attempt >= retryLimit(step, err) || ctx.Err() != nil {
			break
		}
		e.Reporter.Event(step.ID, protocol.EventWarn, fmt.Sprintf("attempt %d failed: %v — retrying", attempt+1, err))
		if sleepCtx(ctx, time.Duration(attempt+1)*retryBackoff) != nil {
			break
		}
	}
	if out == nil {
		out = map[string]any{}
	}
	out["ok"] = err == nil
	if err != nil {
		out["error"] = err.Error()
	}
	e.State.Steps[step.ID] = normalize(out).(map[string]any)
	if err != nil {
		return "", err
	}
	e.Reporter.Event(step.ID, protocol.EventStep, "✔ done")
	if j := e.jump; j != "" {
		e.jump = ""
		return j, nil
	}
	return step.Next, nil
}

func retryLimit(step config.Step, err error) int {
	if isTransient(err) {
		return max(step.Retries, transientRetries)
	}
	return step.Retries
}

var (
	quotaMargin      = 2 * time.Minute
	quotaDefaultWait = 30 * time.Minute
	quotaMaxWait     = 8 * time.Hour
	quotaMaxHits     = 3
	quotaPoll        = 30 * time.Second
)

type quotaWait struct {
	hits   int
	waited time.Duration
}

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
	e.Reporter.Event(step.ID, protocol.EventWarn, msg+" ("+qe.Error()+")")
	e.save(model.StatusRunning, step.ID, protocol.WaitingQuota, msg)
	start := time.Now()
	for left := time.Until(until); left > 0; left = time.Until(until) {
		if err := e.sleep(ctx, min(left, quotaPoll)); err != nil {
			return err
		}
	}
	q.waited += time.Since(start)
	e.Reporter.Event(step.ID, protocol.EventInfo, "Claude quota: retrying")
	e.save(model.StatusRunning, step.ID, "", "")
	return nil
}

func (e *Engine) waitQuotaGate(ctx context.Context, step config.Step) error {
	if e.QuotaGate == nil {
		return nil
	}
	blocked, msg := e.QuotaGate()
	if !blocked {
		return nil
	}
	e.Reporter.Event(step.ID, protocol.EventWarn, msg)
	e.save(model.StatusRunning, step.ID, protocol.WaitingQuota, msg)
	for blocked {
		if err := e.sleep(ctx, quotaPoll); err != nil {
			return err
		}
		var m string
		if blocked, m = e.QuotaGate(); blocked && m != msg {
			msg = m
			e.save(model.StatusRunning, step.ID, protocol.WaitingQuota, msg)
		}
	}
	e.Reporter.Event(step.ID, protocol.EventInfo, "configured quota available again: continuing")
	e.save(model.StatusRunning, step.ID, "", "")
	return nil
}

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
		if k == "prompt" {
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

func (e *Engine) data() map[string]any {
	st := e.State
	var repo config.RepoConfig
	if r, ok := e.Bundle.Project.Repo(st.Repo); ok {
		repo = *r
		repo.BaseBranch = e.runBase()
	}
	var pr model.PullRequest
	if st.PR != nil {
		pr = *st.PR
	}
	return map[string]any{
		"Run":     map[string]any{"ID": e.RunID},
		"Project": map[string]any{"ID": e.Bundle.Project.ID, "Name": e.Bundle.Project.Name},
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
		e.Reporter.Event(step, protocol.EventWarn, "state sync failed: "+err.Error())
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

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ErrCancelled
	}
}

func (e *Engine) sleep(ctx context.Context, d time.Duration) error {
	if err := sleepCtx(ctx, d); err != nil {
		return err
	}
	return e.checkCancelled(ctx)
}

var decisionPoll = 5 * time.Second

func (e *Engine) awaitDecision(ctx context.Context, key string, timeout time.Duration) (d protocol.Decision, ok bool, err error) {
	start := time.Now()
	for {
		c, err := e.Reporter.Control(ctx)
		if err == nil {
			if c.Cancelled {
				return d, false, ErrCancelled
			}
			if d, ok := c.Decisions[key]; ok {
				return d, true, nil
			}
		}
		if timeout > 0 && time.Since(start) > timeout {
			return d, false, nil
		}
		if err := sleepCtx(ctx, decisionPoll); err != nil {
			return d, false, err
		}
	}
}

func (e *Engine) vcs() (vcs.Provider, *config.RepoConfig, error) {
	repo, ok := e.Bundle.Project.Repo(e.State.Repo)
	if !ok {
		return nil, nil, fmt.Errorf("run has no repo selected (repo %q)", e.State.Repo)
	}
	if e.vcsCache == nil {
		e.vcsCache = map[string]vcs.Provider{}
	}
	if p, ok := e.vcsCache[repo.Name]; ok {
		return p, repo, nil
	}
	p, err := e.NewVCS(*repo, e.Secrets)
	if err != nil {
		return nil, nil, err
	}
	p = vcs.Guard(p, e.Bundle.Project.ExternalWrites, e.record)
	e.vcsCache[repo.Name] = p
	return p, repo, nil
}
