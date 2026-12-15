package engine

import (
	"bytes"
	"context"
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
	"github.com/joaovescudero/drover/internal/tracker"
	"github.com/joaovescudero/drover/internal/workspace"
)

// Marker is appended to every comment the orchestrator posts so its own
// comments are never mistaken for reviewer feedback.
const Marker = "<!-- drover -->"

func (e *Engine) dispatch(ctx context.Context, step config.Step, w map[string]any) (map[string]any, error) {
	switch step.Type {
	case "log":
		e.Reporter.Event(step.ID, "info", str(w, "message", ""))
		return nil, nil
	case "set":
		for k, v := range mapOf(w, "vars") {
			e.State.Vars[k] = v
		}
		return nil, nil
	case "workspace.prepare":
		return e.stepPrepare(ctx, step, w)
	case "agent":
		return e.stepAgent(ctx, step, w)
	case "shell":
		return e.stepShell(ctx, step, w)
	case "git.commit_push":
		return e.stepCommitPush(ctx, step, w)
	case "approval":
		return e.stepApproval(ctx, step, w)
	case "ask":
		return e.stepAsk(ctx, step, w)
	case "task.update":
		return e.stepTaskUpdate(ctx, step, w)
	case "confluence.search":
		return e.stepConfluence(ctx, step, w)
	case "tracker.transition":
		to := tracker.MapTransition(e.Project.Tracker, str(w, "to", ""))
		if to == "" {
			return nil, fmt.Errorf("tracker.transition: `to` required")
		}
		return map[string]any{"to": to}, e.Tracker.Transition(ctx, e.State.Task.Key, to)
	case "tracker.comment":
		return nil, e.Tracker.Comment(ctx, e.State.Task.Key, str(w, "body", ""))
	case "vcs.open_pr":
		return e.stepOpenPR(ctx, step, w)
	case "vcs.wait_checks":
		return e.stepWaitChecks(ctx, step, w)
	case "vcs.wait_review":
		return e.stepWaitReview(ctx, step, w)
	case "vcs.comment":
		p, _, err := e.vcs()
		if err != nil {
			return nil, err
		}
		if e.State.PR == nil {
			return nil, fmt.Errorf("no PR yet")
		}
		return nil, p.Comment(ctx, e.State.PR, str(w, "body", "")+"\n\n"+Marker)
	case "vcs.reply_comments":
		return e.stepReplyComments(ctx, step, w)
	case "vcs.merge":
		return e.stepMerge(ctx, step, w)
	case "git.sync_base":
		return e.stepSyncBase(ctx, step, w)
	case "queue.propose":
		return e.stepQueuePropose(ctx, step, w)
	}
	return nil, fmt.Errorf("unknown step type %q", step.Type)
}

// ---------------------------------------------------------------- workspace

func (e *Engine) stepPrepare(ctx context.Context, step config.Step, w map[string]any) (map[string]any, error) {
	st := e.State
	if r := str(w, "repo", ""); r != "" {
		st.Repo = r
	}
	if st.Repo == "" {
		st.Repo = RouteRepo(e.Project, st.Task)
	}
	if st.Repo == "" {
		return nil, fmt.Errorf("could not route task to a repo: add match rules, a default repo, or set the repo on the run in the dashboard")
	}
	_, repo, err := e.vcs()
	if err != nil {
		return nil, err
	}
	if st.Branch == "" {
		def := "ai/{{.Task.Key | lower}}-{{slug .Task.Title}}"
		b, err := render("branch", str(w, "branch", def), e.data())
		if err != nil {
			return nil, err
		}
		st.Branch = strings.Trim(b, "-/")
	}
	base := str(w, "base", repo.BaseBranch)
	if st.Base != "" {
		base = st.Base
	}
	dir, setupOut, err := e.materialize(ctx, step.ID, base, bl(w, "setup", true), step.Timeout.D(), nil)
	if err != nil {
		if setupOut != "" {
			return map[string]any{"output": tailStr(setupOut, 4000)}, err
		}
		return nil, err
	}
	return map[string]any{"repo": st.Repo, "branch": st.Branch, "dir": dir, "base": base}, nil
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

// abortStuckRebase ends a rebase or cherry-pick left half done in the
// checkout, putting the branch back where it was. Agents must not rewrite
// history, but one can still start a rebase (`git -C <dir> rebase` slips past
// a "Bash(git rebase:*)" deny rule) and then be denied --continue/--abort:
// every later step then ran on a detached HEAD and the push failed (initech
// #2188). The base is brought in by git.sync_base (merge) instead.
func (e *Engine) abortStuckRebase(ctx context.Context, stepID string) {
	if e.State.Dir == "" {
		return
	}
	g, err := e.gitFor(e.State.Dir)
	if err != nil {
		return
	}
	for _, op := range []struct{ marker, cmd string }{
		{"rebase-merge", "rebase"}, {"rebase-apply", "rebase"}, {"CHERRY_PICK_HEAD", "cherry-pick"},
	} {
		p, err := g.Run(ctx, "rev-parse", "--git-path", op.marker)
		if err != nil {
			continue
		}
		if p = strings.TrimSpace(p); !filepath.IsAbs(p) {
			p = filepath.Join(e.State.Dir, p)
		}
		if _, err := os.Stat(p); err != nil {
			continue
		}
		if _, err := g.Run(ctx, op.cmd, "--abort"); err != nil {
			e.Reporter.Event(stepID, "warn", fmt.Sprintf("found an unfinished %s in the checkout and could not abort it: %v", op.cmd, err))
			continue
		}
		e.Reporter.Event(stepID, "warn", fmt.Sprintf("found an unfinished %s in the checkout (left by an agent); aborted it, the branch is back where it was", op.cmd))
	}
}

// workDir is the checkout root, or a subdir (monorepo) relative to it.
func (e *Engine) workDir(sub string) string {
	if sub == "" {
		if r, ok := e.Project.Repo(e.State.Repo); ok {
			sub = r.Subdir
		}
	}
	if sub == "" {
		return e.State.Dir
	}
	return filepath.Join(e.State.Dir, sub)
}

// materialize clones the run's repo into this host's run dir, checks out the
// work branch (from origin/<branch> when pushed, else from base) and runs the
// repo setup commands. State.Dir points to the checkout once it is ready.
// beforeCheckout, when set, runs after the fetch with whether origin/<branch>
// exists and may veto the checkout. setupOut is the output of a failed setup
// command.
func (e *Engine) materialize(ctx context.Context, stepID, base string, setup bool, timeout time.Duration, beforeCheckout func(remoteBranch bool) error) (dir, setupOut string, err error) {
	st := e.State
	prov, repo, err := e.vcs()
	if err != nil {
		return "", "", err
	}
	dir = filepath.Join(e.Layout.Run(e.RunID), repo.Name)
	g, err := e.gitFor(dir)
	if err != nil {
		return "", "", err
	}
	e.Reporter.Event(stepID, "info", "cloning/fetching "+prov.CloneURL())
	if err := g.EnsureClone(ctx, prov.CloneURL()); err != nil {
		return "", "", err
	}
	if beforeCheckout != nil {
		_, err := g.Run(ctx, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+st.Branch)
		if err := beforeCheckout(err == nil); err != nil {
			return "", "", err
		}
	}
	if err := g.CheckoutBranch(ctx, st.Branch, base); err != nil {
		return "", "", err
	}
	st.Dir = dir
	if setup {
		for _, c := range repo.Setup {
			e.Reporter.Event(stepID, "info", "setup: "+c)
			if out, err := e.sh(ctx, e.workDir(""), c, nil, timeout); err != nil {
				e.Reporter.Event(stepID, "warn", tailStr(out, 3000))
				// The project's own setup command exiting non-zero (or running
				// past the step timeout) is a failure of the project/host, not
				// of drover: report it as an expected step failure.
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

// ensureWorkspace checks the run's checkout exists on this host. A run
// resumed on another worker (or whose dir was deleted) gets it re-created
// here from the remote: the branch and PR live on origin and are the run's
// source of truth. Agent sessions are local to the old host, so they are
// dropped and session: continue steps start a new one.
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
	dir := filepath.Join(e.Layout.Run(e.RunID), repo.Name)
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
		from = "origin/" + e.runBase(nil, repo.BaseBranch) + " (branch " + st.Branch + " was not pushed)"
		return nil
	}
	st.Dir = ""
	_, _, err = e.materialize(ctx, stepID, e.runBase(nil, repo.BaseBranch), true, 0, check)
	if st.Dir == "" {
		// The checkout never happened: keep pointing at the old path, and
		// drop a clone made here so it is not mistaken for the workspace.
		st.Dir = old
		if os.IsNotExist(existed) {
			_ = os.RemoveAll(dir)
		}
		return err
	}
	st.Sessions = map[string]string{}
	e.Reporter.Event(stepID, "warn", fmt.Sprintf("workspace %s not found on this host; re-created at %s from %s "+
		"(uncommitted or unpushed work from the previous host is not available)", old, dir, from))
	return err
}

// ---------------------------------------------------------------- agent

// resolveAttachments downloads the images referenced in a prompt
// (`attachment:<id>`) to a per-run dir outside the git checkout and appends
// their local paths so the agent can open them. The original text is kept.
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
	b.WriteString("\n\n## Imagens anexadas\nAs referências `attachment:<id>` no texto são imagens; abra-as com a ferramenta Read:\n")
	for _, id := range ids {
		if p, ok := paths[id]; ok {
			fmt.Fprintf(&b, "- attachment:%s → %s\n", id, p)
			continue
		}
		e.Reporter.Event(stepID, "warn", fmt.Sprintf("could not download attachment %s: %v", id, errs[id]))
		fmt.Fprintf(&b, "- attachment:%s → (indisponível)\n", id)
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

func (e *Engine) stepAgent(ctx context.Context, step config.Step, w map[string]any) (map[string]any, error) {
	if err := e.ensureWorkspace(ctx, step.ID); err != nil {
		return nil, err
	}
	e.abortStuckRebase(ctx, step.ID)
	tmpl := str(w, "prompt", "")
	if f := str(w, "prompt_file", ""); f != "" {
		tmpl = e.Bundle.Files[f]
	}
	if strings.TrimSpace(tmpl) == "" {
		return nil, fmt.Errorf("agent step needs prompt or prompt_file")
	}
	// The PR body is not persisted and agents cannot read the PR themselves
	// (gh pr is usually disallowed): fetch it now for prompts that show it,
	// so a reviewer judges the description that is actually on the PR.
	if e.State.PR != nil && strings.Contains(tmpl, ".PR.Body") {
		if err := e.refreshPR(ctx); err != nil {
			e.Reporter.Event(step.ID, "warn", "could not read the PR description for the prompt: "+err.Error())
		}
	}
	prompt, err := render(step.ID+".prompt", tmpl, e.data())
	if err != nil {
		return nil, err
	}
	sys := e.Project.AI.SystemPrompt
	if f, ok := e.Bundle.Files[sys]; ok {
		sys = f
	}
	if extra := str(w, "system_prompt", ""); extra != "" {
		sys = strings.TrimSpace(sys + "\n\n" + extra)
	}
	sys, err = render(step.ID+".system", sys, e.data())
	if err != nil {
		return nil, err
	}
	session := ""
	key := str(w, "session_key", "main")
	switch str(w, "session", "new") {
	case "continue":
		session = e.State.Sessions[key]
	case "new":
	default:
		return nil, fmt.Errorf("session must be new or continue")
	}
	// "Request changes" on the spec: the feedback goes to this step's prompt
	// and the previous session continues, whatever the template says.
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
		if ev.Kind == "usage" {
			return // quota readings are collected by the worker, not logged
		}
		kind := "agent"
		if ev.Kind == "tool" {
			kind = "tool"
		}
		e.Reporter.Event(step.ID, kind, ev.Message)
	})
	out := map[string]any{}
	if res != nil {
		e.callShare(req.SessionID, res)
		e.calls = append(e.calls, res.Records(step.ID)...)
		e.State.CostUSD += res.CostUSD
		if res.SessionID != "" {
			e.State.Sessions[key] = res.SessionID
		}
		out = map[string]any{"output": res.Output, "session_id": res.SessionID, "cost_usd": res.CostUSD,
			"turns": res.Turns, "duration": res.Duration}
	}
	if errors.Is(err, agent.ErrTimeout) {
		// Running out of the step's time is a failure of the work (#239),
		// like a shell step timing out, not an drover error.
		return out, failf("%v", err)
	}
	if err != nil {
		return out, err
	}
	if feedback {
		e.State.SpecFeedback, e.State.FeedbackStep = "", ""
	}
	if str(w, "output", "text") == "json" {
		parsed, perr := extractJSON(res.Output)
		if perr != nil && res.KeptAtDeadline {
			// The deadline stopped an agent that had ended its turn waiting on
			// background work (a build, a poller): its last message is a
			// progress note, not the answer, and its background tasks died with
			// it. Asking it to "resend the JSON" only gets a blocked answer that
			// hides the timeout (initech #2186/#2187), so this is a timeout.
			last := []rune(strings.TrimSpace(res.Output))
			if len(last) > 300 {
				last = append(last[:300], '…')
			}
			return out, failf("%v: the agent was still waiting on background work; last message: %s",
				agent.ErrTimeout, string(last))
		}
		if perr != nil && res.SessionID != "" {
			// One cheap repair turn in the same session instead of losing the work.
			e.Reporter.Event(step.ID, "warn", "invalid JSON in agent output ("+perr.Error()+"); asking the agent to resend it")
			fix := req
			fix.SessionID = res.SessionID
			fix.Prompt = "Your final JSON block could not be parsed (" + perr.Error() + "). Reply with ONLY the corrected JSON object, " +
				"same fields and content, valid JSON (escape newlines and quotes inside strings), no prose and no code fences."
			res2, err2 := e.Agent.Run(ctx, fix, nil)
			if res2 != nil {
				e.callShare(fix.SessionID, res2)
				e.calls = append(e.calls, res2.Records(step.ID)...)
				e.State.CostUSD += res2.CostUSD
			}
			if agent.IsQuota(err2) {
				return out, err2 // waited and retried by runStep, not a JSON error
			}
			if err2 == nil {
				if res2.SessionID != "" {
					e.State.Sessions[key] = res2.SessionID
				}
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
	// An agent step with set_base may name the branch the run should be
	// based on (`base_branch` in its JSON), e.g. a refinement that finds the
	// change must go to a release branch.
	if bl(w, "set_base", false) {
		if b := strings.TrimSpace(str(out, "base_branch", "")); b != "" {
			if err := e.moveToBase(ctx, step.ID, b); err != nil {
				return out, err
			}
		}
	}
	// Agents may signal they cannot proceed (missing info, ambiguous task).
	if blocked, ok := out["blocked"].(bool); ok && blocked {
		return out, blockedf("agent reported blocked: %v", out["reason"])
	}
	// Agents may finish without touching the repository (tracker-only work,
	// already done on the base). Routed with on_no_code only after checking
	// the claim, so an agent that did nothing cannot pass for a success.
	if noCode, ok := out["no_code"].(bool); ok && noCode && step.OnNoCode != "" {
		if err := e.checkNoCode(ctx, out); err != nil {
			return out, err
		}
		e.Reporter.Event(step.ID, "info", "no code change needed: "+str(out, "reason", ""))
		e.jump = step.OnNoCode
	}
	return out, nil
}

// checkNoCode verifies an agent's no_code claim: a reason is given and the
// branch is identical to the base (no uncommitted files, no commits ahead).
func (e *Engine) checkNoCode(ctx context.Context, out map[string]any) error {
	if strings.TrimSpace(str(out, "reason", "")) == "" {
		return failf("agent reported no_code without a reason")
	}
	if err := e.ensureWorkspace(ctx, ""); err != nil {
		return err
	}
	_, repo, err := e.vcs()
	if err != nil {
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
	n, err := g.Ahead(ctx, "origin/"+repo.BaseBranch)
	if err != nil {
		return err
	}
	if n > 0 {
		return failf("agent reported no_code but the branch has %d commit(s) ahead of %s", n, repo.BaseBranch)
	}
	return nil
}

// ---------------------------------------------------------------- shell

func (e *Engine) stepShell(ctx context.Context, step config.Step, w map[string]any) (map[string]any, error) {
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
	res := map[string]any{"output": tailStr(out, 8000), "exit_code": 0}
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			res["exit_code"] = ee.ExitCode()
		}
		e.Reporter.Event(step.ID, "warn", tailStr(out, 3000))
		return res, failf("command failed: %v", err)
	}
	return res, nil
}

// shellGrace is how long a cancelled/timed-out shell command's process
// group gets after SIGTERM before it is SIGKILLed (and Wait stops waiting
// for the output pipes). A var so tests can shorten it.
var shellGrace = 10 * time.Second

// sh runs script with bash in its own process group: on timeout or cancel
// the whole tree is terminated, so leftover children (`cmd &`, test runner
// workers) can't keep the step running. timeout is the step's timeout, used
// only for the output note (0 = unknown).
func (e *Engine) sh(ctx context.Context, dir, script string, extra map[string]string, timeout time.Duration) (string, error) {
	env := e.Env.Clone()
	for k, v := range extra {
		env.Set(k, v)
	}
	cmd := exec.CommandContext(ctx, "bash", "-o", "pipefail", "-c", script)
	cmd.Dir = dir
	cmd.Env = env.List()
	procgroup.Configure(cmd, shellGrace)
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &b, &b
	err := cmd.Run()
	switch {
	case err == nil:
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		if timeout > 0 {
			fmt.Fprintf(&b, "\n[drover: timed out after %s]", timeout)
		} else {
			b.WriteString("\n[drover: timed out]")
		}
	case errors.Is(ctx.Err(), context.Canceled):
		b.WriteString("\n[drover: cancelled]")
	case errors.Is(err, exec.ErrWaitDelay):
		// The script exited 0 but a background child kept the output open:
		// that's success, we just stop waiting for it.
		b.WriteString("\n[drover: background processes still held output; stopped waiting]")
		err = nil
	}
	return e.Secrets.Redact(b.String()), err
}

// ---------------------------------------------------------------- git

func (e *Engine) stepCommitPush(ctx context.Context, step config.Step, w map[string]any) (map[string]any, error) {
	if err := e.ensureWorkspace(ctx, step.ID); err != nil {
		return nil, err
	}
	e.abortStuckRebase(ctx, step.ID)
	_, repo, err := e.vcs()
	if err != nil {
		return nil, err
	}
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
			msg = fmt.Sprintf("%s: %s", e.State.Task.Key, e.State.Task.Title)
		}
		if _, err := g.Run(ctx, "add", "-A"); err != nil {
			return nil, err
		}
		if bad := leftoverConflicts(ctx, g); len(bad) > 0 {
			return nil, failf("unresolved merge conflicts: %s", strings.Join(bad, ", "))
		}
		if _, err := g.Run(ctx, "commit", "--no-edit", "-m", msg); err != nil {
			return nil, err
		}
	}
	base := e.runBase(w, repo.BaseBranch)
	if bl(w, "rebase", true) {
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
		if bl(w, "require_changes", false) {
			return map[string]any{"pushed": false, "sha": sha}, failf("no changes to push")
		}
		return map[string]any{"pushed": false, "sha": sha}, nil
	}
	args := []string{"push", "-u", "origin", "HEAD:refs/heads/" + e.State.Branch}
	if bl(w, "force", false) {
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
	e.Reporter.Event(step.ID, "info", fmt.Sprintf("pushed %d commit(s) to %s (%s)", n, e.State.Branch, short(sha)))
	return map[string]any{"pushed": true, "sha": sha, "commits": n}, nil
}

// runBase is the branch this run's work is based on: the base the run moved
// to (State.Base), else the step's own `with.base`, else the `base` the
// workspace.prepare step checked out (which may override the repo's), else
// the repo's base_branch.
func (e *Engine) runBase(w map[string]any, repoBase string) string {
	if e.State.Base != "" {
		return e.State.Base
	}
	if b := str(w, "base", ""); b != "" {
		return b
	}
	if e.Workflow != nil {
		for _, s := range e.Workflow.Steps {
			if s.Type != "workspace.prepare" {
				continue
			}
			if b, ok := e.State.Steps[s.ID]["base"].(string); ok && b != "" {
				return b
			}
		}
	}
	return repoBase
}

// rebaseBeforeFirstPush replays the branch on the current origin/<base>
// when the branch is not on origin yet. The base may have moved while the
// agent worked; pushing a stale branch makes the PR diff revert those
// commits (GitHub then refuses tokens without the `workflow` scope when
// one of them touched .github/workflows) and starts the PR out of date.
//
// Only the first push is rebased: once the branch is on origin, rewriting
// it would need a force push, and git.sync_base (merge) keeps it current.
// A conflicting rebase is aborted and the branch is pushed as it is, so
// the PR's conflict handling (sync_base + agent) takes over.
func (e *Engine) rebaseBeforeFirstPush(ctx context.Context, stepID string, g *workspace.Git, base string) error {
	if _, err := g.Run(ctx, "ls-remote", "--exit-code", "--heads", "origin", "refs/heads/"+e.State.Branch); err == nil {
		return nil // already pushed
	} else if ee := (*exec.ExitError)(nil); !errors.As(err, &ee) || ee.ExitCode() != 2 {
		return err // 2 = no such ref; anything else is a remote/network error
	}
	if _, err := g.Run(ctx, "fetch", "origin", base); err != nil {
		return err
	}
	ref := "origin/" + base
	if _, err := g.Run(ctx, "merge-base", "--is-ancestor", ref, "HEAD"); err == nil {
		return nil // already on top of the base
	}
	before, _ := g.HeadSHA(ctx)
	if _, err := g.Run(ctx, "rebase", ref); err != nil {
		_, _ = g.Run(ctx, "rebase", "--abort")
		e.Reporter.Event(stepID, "warn", fmt.Sprintf("could not rebase %s on %s (conflicts?); pushing it as is: %v", e.State.Branch, ref, err))
		return nil
	}
	after, _ := g.HeadSHA(ctx)
	e.Reporter.Event(stepID, "info", fmt.Sprintf("rebased %s on %s (%s -> %s)", e.State.Branch, ref, short(before), short(after)))
	return nil
}

// ---------------------------------------------------------------- approval

func (e *Engine) stepApproval(ctx context.Context, step config.Step, w map[string]any) (map[string]any, error) {
	key := fmt.Sprintf("%s#%d", step.ID, e.State.Visits[step.ID])
	msg := str(w, "message", "Approval required")
	// changes_to: step that receives the feedback of "request changes"
	// (without it, requesting changes rejects like before).
	changesTo := str(w, "changes_to", "")
	d, err := e.waitDecision(ctx, step.ID, key, msg, changesTo != "")
	if err != nil {
		return nil, err
	}
	return e.applyDecision(step, d, nil, changesTo, e.followsSpecUpdate(step.ID))
}

// ---------------------------------------------------------------- PR

func (e *Engine) stepOpenPR(ctx context.Context, step config.Step, w map[string]any) (map[string]any, error) {
	p, repo, err := e.vcs()
	if err != nil {
		return nil, err
	}
	pr, err := p.FindOpenPR(ctx, e.State.Branch)
	if err != nil {
		return nil, err
	}
	if pr == nil {
		body := str(w, "body", "")
		if f := str(w, "body_file", ""); f != "" {
			if body, err = render(step.ID+".body_file", e.Bundle.Files[f], e.data()); err != nil {
				return nil, err
			}
		}
		title := str(w, "title", "")
		if title == "" {
			title = fmt.Sprintf("%s: %s", e.State.Task.Key, e.State.Task.Title)
		}
		pr, err = p.OpenPR(ctx, model.PROptions{Title: title, Body: body + "\n\n" + Marker,
			Branch: e.State.Branch, Base: e.runBase(w, repo.BaseBranch), Draft: bl(w, "draft", false)})
		if err != nil {
			return nil, err
		}
		e.Reporter.Event(step.ID, "info", "opened PR "+pr.URL)
	} else {
		e.Reporter.Event(step.ID, "info", "PR already open "+pr.URL)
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

// stepWaitChecks polls CI until all checks finish for the last pushed commit.
//
//	with: timeout (60m), interval (30s), appear_timeout (5m): how long to wait
//	for checks to show up before treating the repo as having none,
//	on_none: success|failure (success); failure stops the run as an
//	environment problem (CI never started: Actions outage, startup_failure,
//	workflow not triggered), never routed to on_failure fix agents,
//	on_conflict: step id to jump to when the host reports merge conflicts
//	with the base (CI does not run on a conflicting PR); without it, a
//	conflict is a step failure right away instead of a wait for checks.
func (e *Engine) stepWaitChecks(ctx context.Context, step config.Step, w map[string]any) (map[string]any, error) {
	p, _, err := e.vcs()
	if err != nil {
		return nil, err
	}
	timeout := dur(w, "timeout", 60*time.Minute)
	interval := dur(w, "interval", 30*time.Second)
	appear := dur(w, "appear_timeout", 5*time.Minute)
	start := time.Now()
	e.save("running", step.ID, "checks", "waiting for CI")
	lastState := ""
	var lastErr error
	// GitHub computes mergeability asynchronously: right after a push it can
	// still report the previous head's "dirty" state. A conflict only counts
	// for the pushed head and when two polls in a row see it (initech #2182/#2183:
	// a stale conflict 1s after push_sync sent the run to sync, which was up
	// to date, and the loop burned max_visits in seconds).
	conflictSeen := 0
	for {
		// A transient PR refresh failure (DNS, 5xx) is treated like a failed
		// Checks call: warn and poll again until the timeout.
		if err := e.refreshPR(ctx); err != nil {
			if e.State.PR == nil || !isTransient(err) {
				return nil, err
			}
			// network blip (host asleep, DNS, GitHub 5xx): keep polling
			e.Reporter.Event(step.ID, "warn", "checks: refresh PR: "+err.Error())
			lastErr = err
		} else if pr := e.State.PR; pr.Merged || pr.State == "closed" {
			return map[string]any{"state": pr.State}, failf("PR is %s", pr.State)
		} else if moved, err := e.followPRBase(ctx, step.ID); err != nil {
			return nil, err
		} else if moved {
			// pushed the branch on its new base: CI starts over on that head
			start, lastState, conflictSeen = time.Now(), "", 0
		} else if stale := e.State.LastPushSHA != "" && !strings.HasPrefix(e.State.LastPushSHA, pr.HeadSHA) && !strings.HasPrefix(pr.HeadSHA, e.State.LastPushSHA); stale {
			conflictSeen = 0 // the host has not seen the push yet: poll again
		} else if pr.Conflicts && conflictSeen == 0 {
			conflictSeen = 1 // maybe stale mergeability: confirm on the next poll
		} else if pr.Conflicts {
			out := map[string]any{"state": "conflicts", "conflicts": true}
			msg := fmt.Sprintf("PR has merge conflicts with %s: CI does not run until they are resolved", pr.Base)
			if to := str(w, "on_conflict", ""); to != "" {
				if e.Workflow.StepIndex(to) < 0 {
					return out, fmt.Errorf("on_conflict: step %q does not exist in the workflow", to)
				}
				e.Reporter.Event(step.ID, "info", msg+" — going to "+to)
				e.jump = to
				return out, nil
			}
			return out, failf("%s", msg)
		} else {
			conflictSeen = 0
			lastErr = nil
			cs, err := p.Checks(ctx, pr)
			if err != nil {
				e.Reporter.Event(step.ID, "warn", "checks: "+err.Error())
				lastErr = err
			} else {
				if cs.State != lastState {
					e.Reporter.Event(step.ID, "info", fmt.Sprintf("CI %s (%d checks)", cs.State, len(cs.Checks)))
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
						if str(w, "on_none", "success") == "failure" {
							return map[string]any{"state": cs.State}, envf("no CI checks reported for %s after %s: CI never started "+
								"(Actions outage or startup_failure, or the workflow was not triggered); re-trigger CI, then retry the run",
								short(pr.HeadSHA), appear)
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
		switch c.Conclusion {
		case "failure", "timed_out", "cancelled", "action_required", "error":
		default:
			if c.Status != "failure" {
				continue
			}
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
func (e *Engine) stepWaitReview(ctx context.Context, step config.Step, w map[string]any) (map[string]any, error) {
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
	require := str(w, "require", "activity")
	includeOutdated := bl(w, "include_outdated", false)
	since := e.State.LastPushAt
	start := time.Now()
	e.save("running", step.ID, "review", "waiting for review")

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
			case "APPROVED":
				approved, changes = true, false
			case "CHANGES_REQUESTED":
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
		switch require {
		case "approval":
			done = (approved || len(pending) > 0 && active) && quiet
		default:
			done = (active || approved || len(pending) > 0) && quiet
		}
		if done {
			sort.Slice(pending, func(i, j int) bool { return pending[i].CreatedAt.Before(pending[j].CreatedAt) })
			for _, c := range pending {
				e.State.SeenComments[c.ID] = true
			}
			e.Reporter.Event(step.ID, "info", fmt.Sprintf("review: approved=%v changes_requested=%v new_comments=%d", approved, changes, len(pending)))
			return map[string]any{"approved": approved, "changes_requested": changes, "count": len(pending),
				"comments": normalize(pending), "comments_md": commentsMarkdown(pending)}, nil
		}
		if time.Since(start) > timeout {
			out := map[string]any{"approved": approved, "changes_requested": changes, "count": 0, "timed_out": true}
			if str(w, "on_timeout", "continue") == "fail" {
				return out, failf("no review after %s", timeout)
			}
			e.Reporter.Event(step.ID, "info", "no new review activity before timeout; continuing")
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
func (e *Engine) stepReplyComments(ctx context.Context, step config.Step, w map[string]any) (map[string]any, error) {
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
		replies, _ = e.State.Steps[rf]["replies"].(map[string]any)
	}
	def := str(w, "body", "Addressed in "+short(e.State.LastPushSHA)+".")
	list, _ := src["comments"].([]any)
	n := 0
	for _, raw := range list {
		m, _ := raw.(map[string]any)
		c := model.Comment{ID: fmt.Sprint(m["id"]), ThreadID: s(m["thread_id"]), Kind: s(m["kind"]), Author: s(m["author"]), Body: s(m["body"])}
		body := def
		if r, ok := replies[c.ID]; ok && fmt.Sprint(r) != "" {
			body = fmt.Sprint(r)
		}
		if err := p.Reply(ctx, e.State.PR, c, body+"\n\n"+Marker, bl(w, "resolve", true)); err != nil {
			e.Reporter.Event(step.ID, "warn", fmt.Sprintf("reply to %s: %v", c.ID, err))
			continue
		}
		n++
	}
	return map[string]any{"replied": n}, nil
}

// stepMerge merges the PR once its checks are green.
//
//	with: method (squash), require_checks (true): refuse to merge unless the
//	checks are success (or none), on_checks: step id to jump to (normally the
//	vcs.wait_checks step) when the checks are not green (pending or failure)
//	or the host refuses the merge because the PR head moved since it was
//	read (GitHub 409 "Head branch was modified") or still expects a required
//	check that has not reported (GitHub 405); the run then waits for CI
//	again instead of failing. Without it, both are step failures
//	(on_failure). Merge conflicts always go to on_failure with conflicts=true.
func (e *Engine) stepMerge(ctx context.Context, step config.Step, w map[string]any) (map[string]any, error) {
	p, _, err := e.vcs()
	if err != nil {
		return nil, err
	}
	onChecks := str(w, "on_checks", "")
	if onChecks != "" && e.Workflow.StepIndex(onChecks) < 0 {
		return nil, fmt.Errorf("on_checks: step %q does not exist in the workflow", onChecks)
	}
	if err := e.refreshPR(ctx); err != nil {
		return nil, err
	}
	if e.State.PR.Merged {
		return map[string]any{"merged": true}, nil
	}
	if bl(w, "require_checks", true) {
		cs, err := p.Checks(ctx, e.State.PR)
		if err != nil {
			return nil, err
		}
		if cs.State != model.CheckSuccess && cs.State != model.CheckNone {
			out := map[string]any{"checks": cs.State}
			if onChecks != "" {
				e.Reporter.Event(step.ID, "info", fmt.Sprintf("checks are %s on %s — going to %s", cs.State, short(e.State.PR.HeadSHA), onChecks))
				e.jump = onChecks
				return out, nil
			}
			return out, failf("refusing to merge: checks are %s", cs.State)
		}
	}
	if err := p.Merge(ctx, e.State.PR, str(w, "method", "squash")); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "conflict") {
			// expected: base moved; on_failure can route to git.sync_base
			return map[string]any{"conflicts": true}, failf("PR has merge conflicts with the base branch: %v", err)
		}
		if onChecks != "" && isHeadMoved(err) {
			// the head changed between the checks read and the merge: its CI
			// has to run (and pass) before merging again
			e.Reporter.Event(step.ID, "info", "PR head changed before the merge ("+err.Error()+") — going to "+onChecks)
			e.jump = onChecks
			return map[string]any{"head_moved": true}, nil
		}
		if onChecks != "" && isChecksExpected(err) {
			// no checks reported yet (a push moments ago) but the branch
			// rules require one: wait for CI instead of failing (initech #2182)
			e.Reporter.Event(step.ID, "info", "the host still expects required checks ("+err.Error()+") — going to "+onChecks)
			e.jump = onChecks
			return map[string]any{"checks": "expected"}, nil
		}
		return nil, err
	}
	e.Reporter.Event(step.ID, "info", "merged "+e.State.PR.URL)
	return map[string]any{"merged": true}, nil
}

// ---------------------------------------------------------------- helpers

// isHeadMoved reports whether a merge was refused because the PR head
// changed since it was read (GitHub: 409 "Head branch was modified"). A
// moved base ("Base branch was modified") is not a head move.
func isHeadMoved(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "head branch was modified")
}

// isChecksExpected reports whether a merge was refused because a required
// status check has not reported yet (GitHub 405 "Required status check
// \"ci\" is expected").
func isChecksExpected(err error) bool {
	if err == nil {
		return false
	}
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "required status check") && strings.Contains(m, "is expected")
}

func str(w map[string]any, k, def string) string {
	if v, ok := w[k]; ok && v != nil {
		if s := fmt.Sprint(v); s != "" {
			return s
		}
	}
	return def
}

func s(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

func bl(w map[string]any, k string, def bool) bool {
	switch v := w[k].(type) {
	case bool:
		return v
	case string:
		return v == "true"
	}
	return def
}

func dur(w map[string]any, k string, def time.Duration) time.Duration {
	if v, ok := w[k]; ok {
		if d, err := time.ParseDuration(fmt.Sprint(v)); err == nil {
			return d
		}
	}
	return def
}

func strList(w map[string]any, k string) []string {
	switch v := w[k].(type) {
	case []any:
		out := make([]string, 0, len(v))
		for _, x := range v {
			out = append(out, fmt.Sprint(x))
		}
		return out
	case string:
		if v == "" {
			return nil
		}
		return strings.Split(v, ",")
	}
	return nil
}

func mapOf(w map[string]any, k string) map[string]any {
	m, _ := w[k].(map[string]any)
	return m
}

func tailStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

// lastLineSuffix returns ": <last non-empty line of out>" (skipping the
// "[drover: …]" notes sh appends), truncated to n bytes, or "" when
// there is none.
func lastLineSuffix(out string, n int) string {
	lines := strings.Split(out, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" || strings.HasPrefix(l, "[drover:") {
			continue
		}
		if len(l) > n {
			l = strings.ToValidUTF8(l[:n], "") + "…"
		}
		return ": " + l
	}
	return ""
}

func short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

// callShare turns the running totals a resumed session reports into this
// call's share, and keeps the session's new totals for its next call.
// resumed is the session the call continued ("" for a new one).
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
