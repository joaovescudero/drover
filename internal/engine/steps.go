package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/attachments"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/procgroup"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/textutil"
	"github.com/joaovescudero/drover/internal/tracker"
	"github.com/joaovescudero/drover/internal/vcs"
	"github.com/joaovescudero/drover/internal/workspace"
)

const Marker = "<!-- drover -->"

func WithMarker(body string) string { return body + "\n\n" + Marker }

func systemPrompt(b *config.Bundle) string {
	sp := b.Project.AI.SystemPrompt
	if f, ok := b.Files[sp]; ok {
		return f
	}
	return sp
}

type stepKind struct {
	run   func(e *Engine, ctx context.Context, step config.Step, w *params) (map[string]any, error)
	agent bool
}

var stepKinds = map[string]stepKind{
	config.StepTypeLog:               {run: (*Engine).stepLog},
	config.StepTypeSet:               {run: (*Engine).stepSet},
	config.StepTypeWorkspacePrepare:  {run: (*Engine).stepPrepare},
	config.StepTypeAgent:             {run: (*Engine).stepAgent, agent: true},
	config.StepTypeShell:             {run: (*Engine).stepShell},
	config.StepTypeGitCommitPush:     {run: (*Engine).stepCommitPush},
	config.StepTypeGitSyncBase:       {run: (*Engine).stepSyncBase},
	config.StepTypeApproval:          {run: (*Engine).stepApproval},
	config.StepTypeAsk:               {run: (*Engine).stepAsk},
	config.StepTypeTaskUpdate:        {run: (*Engine).stepTaskUpdate},
	config.StepTypeConfluenceSearch:  {run: (*Engine).stepConfluence},
	config.StepTypeTrackerTransition: {run: (*Engine).stepTrackerTransition},
	config.StepTypeTrackerComment:    {run: (*Engine).stepTrackerComment},
	config.StepTypeVCSOpenPR:         {run: (*Engine).stepOpenPR},
	config.StepTypeVCSWaitChecks:     {run: (*Engine).stepWaitChecks},
	config.StepTypeVCSWaitReview:     {run: (*Engine).stepWaitReview},
	config.StepTypeVCSComment:        {run: (*Engine).stepVCSComment},
	config.StepTypeVCSReplyComments:  {run: (*Engine).stepReplyComments},
	config.StepTypeVCSMerge:          {run: (*Engine).stepMerge},
	config.StepTypeQueuePropose:      {run: (*Engine).stepQueuePropose},
}

func (e *Engine) dispatch(ctx context.Context, step config.Step, with map[string]any) (map[string]any, error) {
	kind, ok := stepKinds[step.Type]
	if !ok {
		return nil, fmt.Errorf("unknown step type %q", step.Type)
	}
	w := &params{m: with}
	out, err := kind.run(e, ctx, step, w)
	if err == nil && w.err != nil {
		err = w.err
	}
	return out, err
}

func (e *Engine) stepLog(_ context.Context, step config.Step, w *params) (map[string]any, error) {
	e.Reporter.Event(step.ID, protocol.EventInfo, str(w, "message", ""))
	return nil, nil
}

func (e *Engine) stepSet(_ context.Context, _ config.Step, w *params) (map[string]any, error) {
	for k, v := range mapOf(w, "vars") {
		e.State.Vars[k] = v
	}
	return nil, nil
}

func (e *Engine) stepTrackerTransition(ctx context.Context, _ config.Step, w *params) (map[string]any, error) {
	to := tracker.MapTransition(e.Bundle.Project.Tracker, str(w, "to", ""))
	if to == "" {
		return nil, fmt.Errorf("tracker.transition: `to` required")
	}
	return map[string]any{"to": to}, e.Tracker.Transition(ctx, e.State.Task.Key, to)
}

func (e *Engine) stepTrackerComment(ctx context.Context, _ config.Step, w *params) (map[string]any, error) {
	return nil, e.Tracker.Comment(ctx, e.State.Task.Key, str(w, "body", ""))
}

func (e *Engine) stepVCSComment(ctx context.Context, _ config.Step, w *params) (map[string]any, error) {
	p, _, err := e.vcs()
	if err != nil {
		return nil, err
	}
	if e.State.PR == nil {
		return nil, fmt.Errorf("no PR yet")
	}
	return nil, p.Comment(ctx, e.State.PR, WithMarker(str(w, "body", "")))
}

func (e *Engine) stepPrepare(ctx context.Context, step config.Step, w *params) (map[string]any, error) {
	st := e.State
	if r := str(w, "repo", ""); r != "" {
		st.Repo = r
	}
	if st.Repo == "" {
		st.Repo = e.Bundle.Project.RouteRepo(st.Task)
	}
	if st.Repo == "" {
		return nil, fmt.Errorf("could not route task to a repo: add match rules, a default repo, or set the repo on the run in the dashboard")
	}
	_, repo, err := e.vcs()
	if err != nil {
		return nil, err
	}
	if st.Branch == "" {
		b := str(w, "branch", "")
		if b == "" {
			if b, err = render("branch", "ai/{{.Task.Key | lower}}-{{slug .Task.Title}}", e.data()); err != nil {
				return nil, err
			}
		}
		st.Branch = strings.Trim(b, "-/")
	}
	setup := bl(w, "setup", true)
	if w.err != nil {
		return nil, w.err
	}
	st.CheckoutBase = str(w, "base", repo.BaseBranch)
	dir, setupOut, err := e.materialize(ctx, step.ID, e.runBase(), setup, step.Timeout.D(), nil)
	if err != nil {
		if setupOut != "" {
			return map[string]any{"output": textutil.Tail(setupOut, 4000)}, err
		}
		return nil, err
	}
	return map[string]any{"repo": st.Repo, "branch": st.Branch, "dir": dir, "base": e.runBase()}, nil
}

func (e *Engine) gitFor(dir string) (*workspace.Git, error) {
	if e.git != nil && e.git.Dir == dir {
		return e.git, nil
	}
	prov, _, err := e.vcs()
	if err != nil {
		return nil, err
	}
	user, pass := prov.GitCredentials()
	g, err := workspace.NewGit(dir, e.Env, user, pass)
	if err != nil {
		return nil, err
	}
	e.git = g
	return g, nil
}

func (e *Engine) abortStuckRebase(ctx context.Context, stepID string) {
	if e.State.Dir == "" {
		return
	}
	g, err := e.gitFor(e.State.Dir)
	if err != nil {
		return
	}
	for _, op := range []string{workspace.OpRebase, workspace.OpCherryPick} {
		if !g.InProgress(ctx, op) {
			continue
		}
		if err := g.Abort(ctx, op); err != nil {
			e.Reporter.Event(stepID, protocol.EventWarn, fmt.Sprintf("found an unfinished %s in the checkout and could not abort it: %v", op, err))
			continue
		}
		e.Reporter.Event(stepID, protocol.EventWarn, fmt.Sprintf("found an unfinished %s in the checkout (left by an agent); aborted it, the branch is back where it was", op))
	}
}

func (e *Engine) workDir(sub string) string {
	if sub == "" {
		if r, ok := e.Bundle.Project.Repo(e.State.Repo); ok {
			sub = r.Subdir
		}
	}
	if sub == "" {
		return e.State.Dir
	}
	return filepath.Join(e.State.Dir, sub)
}

func (e *Engine) materialize(ctx context.Context, stepID, base string, setup bool, timeout time.Duration, beforeCheckout func(remoteBranch bool) error) (dir, setupOut string, err error) {
	st := e.State
	prov, repo, err := e.vcs()
	if err != nil {
		return "", "", err
	}
	dir = e.Layout.Checkout(e.RunID, repo.Name)
	g, err := e.gitFor(dir)
	if err != nil {
		return "", "", err
	}
	e.Reporter.Event(stepID, protocol.EventInfo, "cloning/fetching "+prov.CloneURL())
	if err := g.EnsureClone(ctx, prov.CloneURL()); err != nil {
		return "", "", err
	}
	if beforeCheckout != nil {
		if err := beforeCheckout(g.OnOrigin(ctx, st.Branch)); err != nil {
			return "", "", err
		}
	}
	if err := g.CheckoutBranch(ctx, st.Branch, base); err != nil {
		return "", "", err
	}
	st.Dir = dir
	if setup {
		for _, c := range repo.Setup {
			e.Reporter.Event(stepID, protocol.EventInfo, "setup: "+c)
			if out, err := e.sh(ctx, e.workDir(""), c, nil, timeout); err != nil {
				e.Reporter.Event(stepID, protocol.EventWarn, textutil.Tail(out, 3000))
				var ee *exec.ExitError
				if errors.Is(ctx.Err(), context.DeadlineExceeded) || (ctx.Err() == nil && errors.As(err, &ee)) {
					return dir, out, failf("setup %q: %v%s", c, err, lastLineSuffix(out, 200))
				}
				return dir, out, fmt.Errorf("setup %q: %w", c, err)
			}
		}
	}
	return dir, "", nil
}

func (e *Engine) ensureWorkspace(ctx context.Context, stepID string) error {
	st := e.State
	if st.Dir == "" {
		return fmt.Errorf("workspace not prepared (add a workspace.prepare step first)")
	}
	_, statErr := os.Stat(st.Dir)
	if statErr == nil {
		return nil
	}
	if !os.IsNotExist(statErr) || st.Repo == "" || st.Branch == "" {
		return fmt.Errorf("workspace %s missing on this host: %w", st.Dir, statErr)
	}
	_, repo, err := e.vcs()
	if err != nil {
		return err
	}
	old, from := st.Dir, ""
	dir := e.Layout.Checkout(e.RunID, repo.Name)
	_, existed := os.Stat(dir)
	check := func(remote bool) error {
		if remote {
			from = "origin/" + st.Branch
			return nil
		}
		if st.PR != nil {
			return failf("workspace %s not found on this host and branch %s is not on origin, though the run has a PR: "+
				"the work from the previous host is unavailable; retry the run from the start", old, st.Branch)
		}
		from = "origin/" + e.runBase() + " (branch " + st.Branch + " was not pushed)"
		return nil
	}
	st.Dir = ""
	_, _, err = e.materialize(ctx, stepID, e.runBase(), true, 0, check)
	if st.Dir == "" {
		st.Dir = old
		if os.IsNotExist(existed) {
			_ = os.RemoveAll(dir)
		}
		return err
	}
	st.Sessions = map[string]string{}
	e.Reporter.Event(stepID, protocol.EventWarn, fmt.Sprintf("workspace %s not found on this host; re-created at %s from %s "+
		"(uncommitted or unpushed work from the previous host is not available)", old, dir, from))
	return err
}

func (e *Engine) resolveAttachments(ctx context.Context, stepID, prompt string) (string, []string) {
	ids := attachments.IDs(prompt)
	if len(ids) == 0 {
		return prompt, nil
	}
	dir := e.Layout.Attachments(e.RunID)
	files, errs := attachments.Materialize(ctx, e.Attachments, dir, ids)
	paths := map[string]string{}
	for _, f := range files {
		paths[f.ID] = f.Path
	}
	var b strings.Builder
	b.WriteString(strings.TrimRight(prompt, "\n"))
	b.WriteString("\n\n## Attached images\nThe `attachment:<id>` references in the text are images; open them with the Read tool:\n")
	for _, id := range ids {
		if p, ok := paths[id]; ok {
			fmt.Fprintf(&b, "- attachment:%s → %s\n", id, p)
			continue
		}
		e.Reporter.Event(stepID, protocol.EventWarn, fmt.Sprintf("could not download attachment %s: %v", id, errs[id]))
		fmt.Fprintf(&b, "- attachment:%s → (unavailable)\n", id)
	}
	if len(files) == 0 {
		return b.String(), nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	return b.String(), []string{abs}
}

func (e *Engine) stepAgent(ctx context.Context, step config.Step, w *params) (map[string]any, error) {
	setBase := bl(w, "set_base", false)
	output := oneOf(w, "output", "text", "json")
	sessionMode := oneOf(w, "session", "new", "continue")
	if w.err != nil {
		return nil, w.err
	}
	if err := e.ensureWorkspace(ctx, step.ID); err != nil {
		return nil, err
	}
	e.abortStuckRebase(ctx, step.ID)
	tmpl := str(w, "prompt", "")
	if f := str(w, config.WithPromptFile, ""); f != "" {
		tmpl = e.Bundle.Files[f]
	}
	if strings.TrimSpace(tmpl) == "" {
		return nil, fmt.Errorf("agent step needs prompt or prompt_file")
	}
	if e.State.PR != nil && strings.Contains(tmpl, ".PR.Body") {
		if err := e.refreshPR(ctx); err != nil {
			e.Reporter.Event(step.ID, protocol.EventWarn, "could not read the PR description for the prompt: "+err.Error())
		}
	}
	prompt, err := render(step.ID+".prompt", tmpl, e.data())
	if err != nil {
		return nil, err
	}
	sys, err := render(step.ID+".system", systemPrompt(e.Bundle), e.data())
	if err != nil {
		return nil, err
	}
	if extra := str(w, "system_prompt", ""); extra != "" {
		sys = strings.TrimSpace(sys + "\n\n" + extra)
	}
	session := ""
	key := str(w, "session_key", "main")
	if sessionMode == "continue" {
		session = e.State.Sessions[key]
	}
	feedback := e.State.SpecFeedback != "" && e.State.FeedbackStep == step.ID
	if feedback {
		prompt = specFeedbackPrompt(prompt, e.State.SpecFeedback)
		if session == "" {
			session = e.State.Sessions[key]
		}
	}
	prompt, addDirs := e.resolveAttachments(ctx, step.ID, prompt)
	req := agent.Request{
		Prompt: prompt, Dir: e.workDir(str(w, "dir", "")), Model: str(w, "model", ""),
		SessionID: session, SystemPrompt: sys, AllowedTools: strList(w, "allowed_tools"),
		AddDirs: addDirs, Timeout: step.Timeout.D(),
	}
	res, err := e.Agent.Run(ctx, req, func(ev agent.Event) {
		switch ev.Kind {
		case agent.EventUsage:
		case agent.EventTool:
			e.Reporter.Event(step.ID, protocol.EventTool, ev.Message)
		default:
			e.Reporter.Event(step.ID, protocol.EventAgent, ev.Message)
		}
	})
	e.account(step.ID, key, req.SessionID, res)
	out := map[string]any{}
	if res != nil {
		out = map[string]any{"output": res.Output, "session_id": res.SessionID, "cost_usd": res.CostUSD,
			"turns": res.Turns, "duration": res.Duration}
	}
	if errors.Is(err, agent.ErrTimeout) {
		return out, failf("%w", err)
	}
	if err != nil {
		return out, err
	}
	if feedback {
		e.State.SpecFeedback, e.State.FeedbackStep = "", ""
	}
	if output == "json" {
		parsed, perr := extractJSON(res.Output)
		if perr != nil && res.KeptAtDeadline {
			return out, failf("%w: the agent was still waiting on background work; last message: %s",
				agent.ErrTimeout, textutil.Truncate(strings.TrimSpace(res.Output), 300))
		}
		if perr != nil && res.SessionID != "" {
			e.Reporter.Event(step.ID, protocol.EventWarn, "invalid JSON in agent output ("+perr.Error()+"); asking the agent to resend it")
			fix := req
			fix.SessionID = res.SessionID
			fix.Prompt = "Your final JSON block could not be parsed (" + perr.Error() + "). Reply with ONLY the corrected JSON object, " +
				"same fields and content, valid JSON (escape newlines and quotes inside strings), no prose and no code fences."
			res2, err2 := e.Agent.Run(ctx, fix, nil)
			e.account(step.ID, key, fix.SessionID, res2)
			if _, quota := errors.AsType[*agent.QuotaError](err2); quota {
				return out, err2
			}
			if err2 == nil {
				parsed, perr = extractJSON(res2.Output)
			}
		}
		if perr != nil {
			return out, perr
		}
		for k, v := range parsed {
			out[k] = v
		}
	}
	if setBase {
		if b := strings.TrimSpace(asString(out["base_branch"])); b != "" {
			if err := e.moveToBase(ctx, step.ID, b); err != nil {
				return out, err
			}
		}
	}
	if blocked, ok := out["blocked"].(bool); ok && blocked {
		return out, blockedf("agent reported blocked: %v", out["reason"])
	}
	if noCode, ok := out["no_code"].(bool); ok && noCode && step.OnNoCode != "" {
		if err := e.checkNoCode(ctx, out); err != nil {
			return out, err
		}
		e.Reporter.Event(step.ID, protocol.EventInfo, "no code change needed: "+asString(out["reason"]))
		e.jump = step.OnNoCode
	}
	return out, nil
}

func (e *Engine) checkNoCode(ctx context.Context, out map[string]any) error {
	if strings.TrimSpace(asString(out["reason"])) == "" {
		return failf("agent reported no_code without a reason")
	}
	if err := e.ensureWorkspace(ctx, ""); err != nil {
		return err
	}
	g, err := e.gitFor(e.State.Dir)
	if err != nil {
		return err
	}
	dirty, err := g.HasChanges(ctx)
	if err != nil {
		return err
	}
	if dirty {
		return failf("agent reported no_code but left uncommitted changes in the checkout")
	}
	base := e.runBase()
	n, err := g.Ahead(ctx, "origin/"+base)
	if err != nil {
		return err
	}
	if n > 0 {
		return failf("agent reported no_code but the branch has %d commit(s) ahead of %s", n, base)
	}
	return nil
}

func (e *Engine) stepShell(ctx context.Context, step config.Step, w *params) (map[string]any, error) {
	if err := e.ensureWorkspace(ctx, step.ID); err != nil {
		return nil, err
	}
	script := str(w, "run", "")
	if script == "" {
		return nil, fmt.Errorf("shell step needs `run`")
	}
	env := map[string]string{}
	for k, v := range mapOf(w, "env") {
		env[k] = fmt.Sprint(v)
	}
	out, err := e.sh(ctx, e.workDir(str(w, "dir", "")), script, env, step.Timeout.D())
	res := map[string]any{"output": textutil.Tail(out, 8000), "exit_code": 0}
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			res["exit_code"] = ee.ExitCode()
		}
		e.Reporter.Event(step.ID, protocol.EventWarn, textutil.Tail(out, 3000))
		return res, failf("command failed: %v", err)
	}
	return res, nil
}

var shellGrace = procgroup.DefaultGrace

func (e *Engine) sh(ctx context.Context, dir, script string, extra map[string]string, timeout time.Duration) (string, error) {
	out, err := workspace.Shell{Dir: dir, Script: script, Env: e.Env, Extra: extra, Timeout: timeout, Grace: shellGrace}.Run(ctx)
	return e.Secrets.Redact(out), err
}

func (e *Engine) stepCommitPush(ctx context.Context, step config.Step, w *params) (map[string]any, error) {
	if err := e.ensureWorkspace(ctx, step.ID); err != nil {
		return nil, err
	}
	base := e.stepBase(w)
	rebase, requireChanges, force := bl(w, "rebase", true), bl(w, "require_changes", false), bl(w, "force", false)
	if w.err != nil {
		return nil, w.err
	}
	e.abortStuckRebase(ctx, step.ID)
	g, err := e.gitFor(e.State.Dir)
	if err != nil {
		return nil, err
	}
	changed, err := g.HasChanges(ctx)
	if err != nil {
		return nil, err
	}
	if changed {
		msg := str(w, "message", "")
		if msg == "" {
			msg = e.defaultTitle()
		}
		if _, err := g.Run(ctx, "add", "-A"); err != nil {
			return nil, err
		}
		if bad, err := g.UnresolvedConflicts(ctx); err != nil {
			return nil, err
		} else if len(bad) > 0 {
			return nil, failf("unresolved merge conflicts: %s", strings.Join(bad, ", "))
		}
		if _, err := g.Run(ctx, "commit", "--no-edit", "-m", msg); err != nil {
			return nil, err
		}
	}
	if rebase {
		if err := e.rebaseBeforeFirstPush(ctx, step.ID, g, base); err != nil {
			return nil, err
		}
	}
	n, err := g.Unpushed(ctx, e.State.Branch, base)
	if err != nil {
		return nil, err
	}
	sha, _ := g.HeadSHA(ctx)
	if n == 0 {
		if requireChanges {
			return map[string]any{"pushed": false, "sha": sha}, failf("no changes to push")
		}
		return map[string]any{"pushed": false, "sha": sha}, nil
	}
	args := []string{"push", "-u", "origin", "HEAD:refs/heads/" + e.State.Branch}
	if force {
		args = append(args, "--force-with-lease")
	}
	if _, err := g.Run(ctx, args...); err != nil {
		if !isWorkflowScopeRefusal(err.Error()) {
			return nil, err
		}
		if n, err = e.pushAfterBaseMerge(ctx, step.ID, g, base, args, err); err != nil {
			return nil, err
		}
		sha, _ = g.HeadSHA(ctx)
	}
	e.State.LastPushAt = time.Now().UTC()
	e.State.LastPushSHA = sha
	e.Reporter.Event(step.ID, protocol.EventInfo, fmt.Sprintf("pushed %d commit(s) to %s (%s)", n, e.State.Branch, textutil.ShortSHA(sha)))
	return map[string]any{"pushed": true, "sha": sha, "commits": n}, nil
}

func (e *Engine) runBase() string {
	if b := cmp.Or(e.State.Base, e.State.CheckoutBase); b != "" {
		return b
	}
	if r, ok := e.Bundle.Project.Repo(e.State.Repo); ok {
		return r.BaseBranch
	}
	return ""
}

func (e *Engine) stepBase(w *params) string {
	if e.State.Base != "" {
		return e.State.Base
	}
	return str(w, "base", e.runBase())
}

func (e *Engine) defaultTitle() string {
	return fmt.Sprintf("%s: %s", e.State.Task.Key, e.State.Task.Title)
}

func (e *Engine) rebaseBeforeFirstPush(ctx context.Context, stepID string, g *workspace.Git, base string) error {
	if sha, err := g.RemoteBranchSHA(ctx, e.State.Branch); err != nil || sha != "" {
		return err
	}
	if _, err := g.Run(ctx, "fetch", "origin", base); err != nil {
		return err
	}
	ref := "origin/" + base
	if _, err := g.Run(ctx, "merge-base", "--is-ancestor", ref, "HEAD"); err == nil {
		return nil
	}
	before, _ := g.HeadSHA(ctx)
	if _, err := g.Run(ctx, "rebase", ref); err != nil {
		if aerr := g.Abort(ctx, workspace.OpRebase); aerr != nil {
			return fmt.Errorf("rebase %s on %s: %v; abort: %w", e.State.Branch, ref, err, aerr)
		}
		e.Reporter.Event(stepID, protocol.EventWarn, fmt.Sprintf("could not rebase %s on %s (conflicts?); pushing it as is: %v", e.State.Branch, ref, err))
		return nil
	}
	after, _ := g.HeadSHA(ctx)
	e.Reporter.Event(stepID, protocol.EventInfo, fmt.Sprintf("rebased %s on %s (%s -> %s)", e.State.Branch, ref, textutil.ShortSHA(before), textutil.ShortSHA(after)))
	return nil
}

func (e *Engine) stepApproval(ctx context.Context, step config.Step, w *params) (map[string]any, error) {
	key := protocol.GateKey(step.ID, e.State.Visits[step.ID])
	msg := str(w, "message", "Approval required")
	changesTo := str(w, config.WithChangesTo, "")
	d, err := e.waitDecision(ctx, step.ID, key, msg, changesTo != "")
	if err != nil {
		return nil, err
	}
	return e.applyDecision(step, d, nil, changesTo, e.followsSpecUpdate(step.ID))
}

func (e *Engine) stepOpenPR(ctx context.Context, step config.Step, w *params) (map[string]any, error) {
	p, _, err := e.vcs()
	if err != nil {
		return nil, err
	}
	pr, err := p.FindOpenPR(ctx, e.State.Branch)
	if err != nil {
		return nil, err
	}
	if pr == nil {
		body := str(w, "body", "")
		if f := str(w, config.WithBodyFile, ""); f != "" {
			if body, err = render(step.ID+".body_file", e.Bundle.Files[f], e.data()); err != nil {
				return nil, err
			}
		}
		title := str(w, "title", "")
		if title == "" {
			title = e.defaultTitle()
		}
		draft := bl(w, "draft", false)
		if w.err != nil {
			return nil, w.err
		}
		pr, err = p.OpenPR(ctx, model.PROptions{Title: title, Body: WithMarker(body),
			Branch: e.State.Branch, Base: e.stepBase(w), Draft: draft})
		if err != nil {
			return nil, err
		}
		e.Reporter.Event(step.ID, protocol.EventInfo, "opened PR "+pr.URL)
	} else {
		e.Reporter.Event(step.ID, protocol.EventInfo, "PR already open "+pr.URL)
	}
	e.State.PR = pr
	return map[string]any{"url": pr.URL, "number": pr.Number, "id": pr.ID}, nil
}

func (e *Engine) refreshPR(ctx context.Context) error {
	p, _, err := e.vcs()
	if err != nil {
		return err
	}
	if e.State.PR == nil {
		pr, err := p.FindOpenPR(ctx, e.State.Branch)
		if err != nil {
			return err
		}
		if pr == nil {
			return fmt.Errorf("no PR for branch %s", e.State.Branch)
		}
		e.State.PR = pr
		return nil
	}
	pr, err := p.GetPR(ctx, e.State.PR.ID)
	if err != nil {
		return err
	}
	e.State.PR = pr
	return nil
}

func (e *Engine) stepWaitChecks(ctx context.Context, step config.Step, w *params) (map[string]any, error) {
	p, _, err := e.vcs()
	if err != nil {
		return nil, err
	}
	timeout := dur(w, "timeout", 60*time.Minute)
	interval := dur(w, "interval", 30*time.Second)
	appear := dur(w, "appear_timeout", 5*time.Minute)
	onNone := oneOf(w, "on_none", model.CheckSuccess, model.CheckFailure)
	onConflict := str(w, config.WithOnConflict, "")
	if w.err != nil {
		return nil, w.err
	}
	start := time.Now()
	e.save(model.StatusRunning, step.ID, protocol.WaitingChecks, "waiting for CI")
	lastState := ""
	var lastErr error
	conflictSeen := 0
	for {
		if err := e.refreshPR(ctx); err != nil {
			if e.State.PR == nil || !isTransient(err) {
				return nil, err
			}
			e.Reporter.Event(step.ID, protocol.EventWarn, "checks: refresh PR: "+err.Error())
			lastErr = err
		} else if pr := e.State.PR; pr.Merged || pr.State == model.PRClosed {
			return map[string]any{"state": pr.State}, failf("PR is %s", pr.State)
		} else if moved, err := e.followPRBase(ctx, step.ID); err != nil {
			return nil, err
		} else if moved {
			start, lastState, conflictSeen = time.Now(), "", 0
		} else if stale := e.State.LastPushSHA != "" && !strings.HasPrefix(e.State.LastPushSHA, pr.HeadSHA) && !strings.HasPrefix(pr.HeadSHA, e.State.LastPushSHA); stale {
			conflictSeen = 0
		} else if pr.Conflicts && conflictSeen == 0 {
			conflictSeen = 1
		} else if pr.Conflicts {
			out := map[string]any{"state": "conflicts", "conflicts": true}
			msg := fmt.Sprintf("PR has merge conflicts with %s: CI does not run until they are resolved", pr.Base)
			if onConflict != "" {
				e.Reporter.Event(step.ID, protocol.EventInfo, msg+" — going to "+onConflict)
				e.jump = onConflict
				return out, nil
			}
			return out, failf("%s", msg)
		} else {
			conflictSeen = 0
			lastErr = nil
			cs, err := p.Checks(ctx, pr)
			if err != nil {
				e.Reporter.Event(step.ID, protocol.EventWarn, "checks: "+err.Error())
				lastErr = err
			} else {
				if cs.State != lastState {
					e.Reporter.Event(step.ID, protocol.EventInfo, fmt.Sprintf("CI %s (%d checks)", cs.State, len(cs.Checks)))
					lastState = cs.State
				}
				switch cs.State {
				case model.CheckSuccess:
					return map[string]any{"state": cs.State, "checks": len(cs.Checks)}, nil
				case model.CheckFailure:
					failed, summary := failedChecks(cs)
					return map[string]any{"state": cs.State, "failed": failed, "summary": summary}, failf("CI failed: %s", strings.Join(failed, ", "))
				case model.CheckNone:
					if time.Since(start) > appear {
						if onNone == model.CheckFailure {
							return map[string]any{"state": cs.State}, envf("no CI checks reported for %s after %s: CI never started "+
								"(Actions outage or startup_failure, or the workflow was not triggered); re-trigger CI, then retry the run",
								textutil.ShortSHA(pr.HeadSHA), appear)
						}
						return map[string]any{"state": cs.State}, nil
					}
				}
			}
		}
		if time.Since(start) > timeout {
			if lastErr != nil {
				return map[string]any{"state": "timeout"}, failf("CI still pending after %s (last error: %v)", timeout, lastErr)
			}
			return map[string]any{"state": "timeout"}, failf("CI still pending after %s", timeout)
		}
		if err := e.sleep(ctx, interval); err != nil {
			return nil, err
		}
	}
}

func failedChecks(cs model.CheckStatus) ([]string, string) {
	var names []string
	var b strings.Builder
	for _, c := range cs.Checks {
		if !c.Failed() {
			continue
		}
		names = append(names, c.Name)
		fmt.Fprintf(&b, "### %s (%s)\n%s\n%s\n\n", c.Name, c.Conclusion, c.URL, c.Summary)
	}
	return names, b.String()
}

// stepWaitReview waits for reviewer feedback after the last push.
//
//	with:
//	  authors: [coderabbitai, "copilot"]   substring match on author (empty = anyone but us)
//	  exclude_authors: [...]
//	  timeout: 30m          give up waiting (outcome per on_timeout)
//	  on_timeout: continue  continue (no comments) | fail
//	  interval: 30s
//	  settle: 2m            quiet period after the latest activity before returning
//	  require: activity     activity: any new review/comment | approval: wait until approved
//	  include_outdated: false
//
// Output: approved, changes_requested, count, comments[], comments_md.
func (e *Engine) stepWaitReview(ctx context.Context, step config.Step, w *params) (map[string]any, error) {
	p, _, err := e.vcs()
	if err != nil {
		return nil, err
	}
	if err := e.refreshPR(ctx); err != nil {
		return nil, err
	}
	authors := strList(w, "authors")
	excluded := strList(w, "exclude_authors")
	timeout := dur(w, "timeout", 30*time.Minute)
	interval := dur(w, "interval", 30*time.Second)
	settle := dur(w, "settle", 2*time.Minute)
	require := oneOf(w, "require", "activity", "approval")
	onTimeout := oneOf(w, "on_timeout", "continue", "fail")
	includeOutdated := bl(w, "include_outdated", false)
	if w.err != nil {
		return nil, w.err
	}
	since := e.State.LastPushAt
	start := time.Now()
	e.save(model.StatusRunning, step.ID, protocol.WaitingReview, "waiting for review")

	matches := func(author string) bool {
		a := strings.ToLower(author)
		for _, x := range excluded {
			if strings.Contains(a, strings.ToLower(x)) {
				return false
			}
		}
		if len(authors) == 0 {
			return true
		}
		for _, x := range authors {
			if strings.Contains(a, strings.ToLower(x)) {
				return true
			}
		}
		return false
	}
	for {
		reviews, err := p.Reviews(ctx, e.State.PR)
		if err != nil {
			return nil, err
		}
		comments, err := p.Comments(ctx, e.State.PR)
		if err != nil {
			return nil, err
		}
		var latest time.Time
		approved, changes := false, false
		for _, r := range reviews {
			if !matches(r.Author) {
				continue
			}
			if r.SubmittedAt.After(latest) {
				latest = r.SubmittedAt
			}
			switch r.State {
			case model.ReviewApproved:
				approved, changes = true, false
			case model.ReviewChangesRequested:
				changes, approved = true, false
			}
		}
		var pending []model.Comment
		for _, c := range comments {
			if !matches(c.Author) || strings.Contains(c.Body, Marker) || c.Resolved || (c.Outdated && !includeOutdated) {
				continue
			}
			if c.CreatedAt.After(latest) {
				latest = c.CreatedAt
			}
			if e.State.SeenComments[c.ID] {
				continue
			}
			pending = append(pending, c)
		}
		active := latest.After(since)
		quiet := time.Since(latest) >= settle
		done := false
		if require == "approval" {
			done = (approved || len(pending) > 0 && active) && quiet
		} else {
			done = (active || approved || len(pending) > 0) && quiet
		}
		if done {
			sort.Slice(pending, func(i, j int) bool { return pending[i].CreatedAt.Before(pending[j].CreatedAt) })
			for _, c := range pending {
				e.State.SeenComments[c.ID] = true
			}
			e.Reporter.Event(step.ID, protocol.EventInfo, fmt.Sprintf("review: approved=%v changes_requested=%v new_comments=%d", approved, changes, len(pending)))
			return map[string]any{"approved": approved, "changes_requested": changes, "count": len(pending),
				"comments": normalize(pending), "comments_md": commentsMarkdown(pending)}, nil
		}
		if time.Since(start) > timeout {
			out := map[string]any{"approved": approved, "changes_requested": changes, "count": 0, "timed_out": true}
			if onTimeout == "fail" {
				return out, failf("no review after %s", timeout)
			}
			e.Reporter.Event(step.ID, protocol.EventInfo, "no new review activity before timeout; continuing")
			return out, nil
		}
		if err := e.sleep(ctx, interval); err != nil {
			return nil, err
		}
	}
}

func commentsMarkdown(cs []model.Comment) string {
	var b strings.Builder
	for i, c := range cs {
		loc := ""
		if c.Path != "" {
			loc = fmt.Sprintf(" `%s:%d`", c.Path, c.Line)
		}
		fmt.Fprintf(&b, "%d. [id:%s] **%s**%s (%s)\n%s\n\n", i+1, c.ID, c.Author, loc, c.Kind, indentQuote(c.Body))
	}
	return b.String()
}

func indentQuote(s string) string {
	return "> " + strings.ReplaceAll(strings.TrimSpace(s), "\n", "\n> ")
}

// stepReplyComments answers comments returned by a wait_review step.
//
//	with: from: <wait_review step id>, body: template, resolve: true,
//	      replies_from: <agent step id with output json {"replies":{"<id>":"text"}}>
func (e *Engine) stepReplyComments(ctx context.Context, step config.Step, w *params) (map[string]any, error) {
	p, _, err := e.vcs()
	if err != nil {
		return nil, err
	}
	from := str(w, "from", "")
	src, ok := e.State.Steps[from]
	if !ok {
		return nil, fmt.Errorf("reply_comments: step %q has no output", from)
	}
	var replies map[string]any
	if rf := str(w, "replies_from", ""); rf != "" {
		out, ok := e.State.Steps[rf]
		if !ok {
			return nil, fmt.Errorf("reply_comments: replies_from step %q has no output", rf)
		}
		if r, ok := out["replies"]; ok && r != nil {
			if replies, ok = r.(map[string]any); !ok {
				return nil, fmt.Errorf("reply_comments: replies of step %q must map comment ids to replies, got %T", rf, r)
			}
		}
	}
	def := str(w, "body", "Addressed in "+textutil.ShortSHA(e.State.LastPushSHA)+".")
	resolve := bl(w, "resolve", true)
	if w.err != nil {
		return nil, w.err
	}
	var list []model.Comment
	if raw, err := json.Marshal(src["comments"]); err != nil || json.Unmarshal(raw, &list) != nil {
		return nil, fmt.Errorf("reply_comments: comments of step %q are not a comment list", from)
	}
	n := 0
	var lastErr error
	for _, c := range list {
		body := def
		if r, ok := replies[c.ID]; ok && fmt.Sprint(r) != "" {
			body = fmt.Sprint(r)
		}
		if err := p.Reply(ctx, e.State.PR, c, WithMarker(body), resolve); err != nil {
			e.Reporter.Event(step.ID, protocol.EventWarn, fmt.Sprintf("reply to %s: %v", c.ID, err))
			if !errors.Is(err, vcs.ErrNotResolved) {
				lastErr = err
				continue
			}
		}
		n++
	}
	if n == 0 && lastErr != nil {
		return map[string]any{"replied": 0}, fmt.Errorf("reply_comments: no reply could be posted: %w", lastErr)
	}
	return map[string]any{"replied": n}, nil
}

func (e *Engine) stepMerge(ctx context.Context, step config.Step, w *params) (map[string]any, error) {
	p, _, err := e.vcs()
	if err != nil {
		return nil, err
	}
	onChecks := str(w, config.WithOnChecks, "")
	requireChecks := bl(w, "require_checks", true)
	if w.err != nil {
		return nil, w.err
	}
	if err := e.refreshPR(ctx); err != nil {
		return nil, err
	}
	if e.State.PR.Merged {
		return map[string]any{"merged": true}, nil
	}
	if requireChecks {
		cs, err := p.Checks(ctx, e.State.PR)
		if err != nil {
			return nil, err
		}
		if cs.State != model.CheckSuccess && cs.State != model.CheckNone {
			out := map[string]any{"checks": cs.State}
			if onChecks != "" {
				e.Reporter.Event(step.ID, protocol.EventInfo, fmt.Sprintf("checks are %s on %s — going to %s", cs.State, textutil.ShortSHA(e.State.PR.HeadSHA), onChecks))
				e.jump = onChecks
				return out, nil
			}
			return out, failf("refusing to merge: checks are %s", cs.State)
		}
	}
	if err := p.Merge(ctx, e.State.PR, str(w, "method", "")); err != nil {
		if errors.Is(err, vcs.ErrMergeConflict) {
			return map[string]any{"conflicts": true}, failf("PR has merge conflicts with the base branch: %v", err)
		}
		if onChecks != "" && errors.Is(err, vcs.ErrHeadMoved) {
			e.Reporter.Event(step.ID, protocol.EventInfo, "PR head changed before the merge ("+err.Error()+") — going to "+onChecks)
			e.jump = onChecks
			return map[string]any{"head_moved": true}, nil
		}
		if onChecks != "" && errors.Is(err, vcs.ErrChecksExpected) {
			e.Reporter.Event(step.ID, protocol.EventInfo, "the host still expects required checks ("+err.Error()+") — going to "+onChecks)
			e.jump = onChecks
			return map[string]any{"checks": "expected"}, nil
		}
		return nil, err
	}
	e.Reporter.Event(step.ID, protocol.EventInfo, "merged "+e.State.PR.URL)
	return map[string]any{"merged": true}, nil
}

func lastLineSuffix(out string, n int) string {
	lines := strings.Split(out, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" || strings.HasPrefix(l, workspace.ShellNote) {
			continue
		}
		return ": " + textutil.Truncate(l, n)
	}
	return ""
}

func (e *Engine) account(stepID, sessionKey, resumed string, res *agent.Result) {
	if res == nil {
		return
	}
	e.callShare(resumed, res)
	e.calls = append(e.calls, res.Records(stepID)...)
	e.State.CostUSD += res.CostUSD
	if res.SessionID != "" {
		e.State.Sessions[sessionKey] = res.SessionID
	}
}

func (e *Engine) callShare(resumed string, res *agent.Result) {
	total := res.Total()
	if prev, ok := e.State.SessionTotals[resumed]; ok && resumed != "" {
		res.Subtract(prev)
	}
	if res.SessionID == "" {
		return
	}
	if e.State.SessionTotals == nil {
		e.State.SessionTotals = map[string]agent.SessionTotal{}
	}
	e.State.SessionTotals[res.SessionID] = total
}
