package worker

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/procgroup"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/quota"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/vcs"
	"github.com/joaovescudero/drover/internal/workspace"
)

//go:embed autopilot_prompt.md
var defaultAutopilotPrompt string

const (
	outputLines   = 200   // lines of each command/app output given to the agent
	outputMaxSize = 24000 // bytes cap per output
	probeEvery    = time.Hour
	maxBriefing   = 20000
)

// ------------------------------------------------------------------ usage

// noteUsage returns a callback storing the latest quota reading of a project.
func (w *Worker) noteUsage(project string) func(*model.Usage) {
	return func(u *model.Usage) {
		if u == nil {
			return
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if cur := w.usage[project]; cur == nil || !u.At.Before(cur.At) {
			c := *model.MergeUsage(cur, u, u.At)
			w.usage[project] = &c
		}
	}
}

// quotaGate is the engine's QuotaGate for a project: the server's ai.quota
// state of its subscription (caps, reading, costs), re-evaluated now with
// the newest reading this host has from any project on that subscription.
func (w *Worker) quotaGate(project string) func() (bool, string) {
	return func() (bool, string) {
		now := time.Now()
		w.mu.Lock()
		st := w.quota[w.quotaSubs[project]]
		var best *model.Usage
		if st != nil {
			best = st.Usage
			for p, u := range w.usage {
				b := w.bundles[p]
				if b == nil || b.Project.SubscriptionID() != st.Subscription || u == nil {
					continue
				}
				if best == nil || u.At.After(best.At) {
					best = model.MergeUsage(best, u, now)
				}
			}
		}
		w.mu.Unlock()
		if st == nil {
			return false, ""
		}
		q := quota.Evaluate(quota.Input{Subscription: st.Subscription, Caps: st.Caps, Usage: best, Spent: st.Spent, Now: now})
		return q.Blocked, q.Message(nil)
	}
}

func (w *Worker) usageSnapshot() map[string]*model.Usage {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.usage) == 0 {
		return nil
	}
	out := make(map[string]*model.Usage, len(w.usage))
	for k, v := range w.usage {
		c := *v
		out[k] = &c
	}
	return out
}

// syncUsageProbes runs a minimal prompt for projects whose quota is unknown,
// so the autopilot guard gets a reading (at most once an hour per project).
func (w *Worker) syncUsageProbes(ctx context.Context, projects []string) {
	if w.draining() {
		return
	}
	for _, p := range projects {
		w.mu.Lock()
		last := w.probes[p]
		_, running := w.cycles[p]
		if running || time.Since(last) < probeEvery {
			w.mu.Unlock()
			continue
		}
		w.probes[p] = time.Now()
		w.mu.Unlock()
		go func() {
			if _, err := w.runPing(ctx, p); err != nil {
				w.log.Warn("usage probe failed", "project", p, "err", err)
			}
		}()
	}
}

// syncUsagePings pings the subscription of each project the server asked
// for (ai.ping slot or manual ping). Unlike the probe there is no hourly
// limit: the server decides when; only one ping per project runs at a time.
// The outcome goes back to the server on the next heartbeat.
func (w *Worker) syncUsagePings(ctx context.Context, projects []string) {
	for _, p := range projects {
		w.mu.Lock()
		busy := w.pinging[p]
		w.pinging[p] = true
		w.mu.Unlock()
		if busy {
			w.log.Info("subscription ping already running", "project", p)
			continue
		}
		go func() {
			res := protocol.PingResult{Result: protocol.PingOK}
			out, err := w.runPing(ctx, p)
			switch {
			case err != nil:
				res.Result, res.Detail = protocol.PingFailed, err.Error()
			case out != nil && out.IsError:
				res.Result, res.Detail = protocol.PingFailed, strings.TrimSpace(out.Output)
				if res.Detail == "" {
					res.Detail = "agent reported an error"
				}
			case out != nil && out.Usage != nil && (out.Usage.Status == "rejected" || out.Usage.FiveHourStatus == "rejected"):
				res.Result, res.Detail = protocol.PingFailed, "rejected: subscription limit reached"
			}
			res.At = time.Now().UTC()
			if res.Result == protocol.PingOK {
				attrs := []any{"project", p}
				if out != nil && out.Usage != nil && !out.Usage.FiveHourResetsAt.IsZero() {
					attrs = append(attrs, "five_hour_resets_at", out.Usage.FiveHourResetsAt)
				}
				if out != nil {
					attrs = append(attrs, "cost_usd", out.CostUSD)
				}
				w.log.Info("subscription ping ok", attrs...)
			} else {
				w.log.Warn("subscription ping failed", "project", p, "err", res.Detail)
			}
			w.mu.Lock()
			w.pingResults[p] = res
			delete(w.pinging, p)
			w.mu.Unlock()
		}()
	}
}

// takePingResults returns the finished pings to report and forgets them.
func (w *Worker) takePingResults() map[string]protocol.PingResult {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.pingResults) == 0 {
		return nil
	}
	out := w.pingResults
	w.pingResults = map[string]protocol.PingResult{}
	return out
}

// restorePingResults puts back results a failed heartbeat did not deliver
// (unless a newer one replaced them).
func (w *Worker) restorePingResults(rs map[string]protocol.PingResult) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for p, r := range rs {
		if _, ok := w.pingResults[p]; !ok {
			w.pingResults[p] = r
		}
	}
}

// runPing sends the minimal prompt ("Reply with OK.", haiku) with the
// project's credentials through the agent slots; the quota reading it
// yields is stored like any other. Shared by the usage probe and the
// subscription ping. Not a run: nothing is reported besides the reading.
func (w *Worker) runPing(ctx context.Context, project string) (*agent.Result, error) {
	b := w.bundle(project)
	if b == nil {
		return nil, fmt.Errorf("project %s not loaded on this worker", project)
	}
	newRunner := w.pingRunner
	if newRunner == nil {
		newRunner = w.agentFor
	}
	r, dir, err := newRunner(b)
	if err != nil {
		return nil, err
	}
	r = &slotRunner{Runner: r, slots: w.slots, rep: logSink{w.log.With("project", project)}, onUsage: w.noteUsage(project)}
	pctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	return r.Run(pctx, agent.Request{Prompt: "Reply with OK.", Dir: dir, Model: "haiku", Timeout: 2 * time.Minute}, nil)
}

// agentFor builds the project's agent runner and its scratch dir.
func (w *Worker) agentFor(b *config.Bundle) (agent.Runner, string, error) {
	sec, layout, env, err := w.projectDeps(b)
	if err != nil {
		return nil, "", err
	}
	r, err := agent.New(&b.Project, layout, env, sec, w.hostExtras())
	if err != nil {
		return nil, "", err
	}
	return r, layout.Tmp(), nil
}

// logSink sends progress lines to the worker log.
type logSink struct{ log *slog.Logger }

func (l logSink) Event(step, kind, msg string) {
	if kind == "error" || kind == "warn" {
		l.log.Warn(msg, "step", step)
		return
	}
	l.log.Debug(msg, "step", step, "kind", kind)
}

// ------------------------------------------------------------------ cycles

func (w *Worker) cycleIDs() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, id := range w.cycles {
		if id != "" {
			out = append(out, id)
		}
	}
	return out
}

// syncAutopilot starts a cycle for each due project not already running one.
func (w *Worker) syncAutopilot(ctx context.Context, due []string) {
	if w.draining() {
		return
	}
	for _, p := range due {
		w.mu.Lock()
		_, running := w.cycles[p]
		if !running {
			w.cycles[p] = ""
		}
		w.mu.Unlock()
		if running {
			continue
		}
		go func() {
			defer func() {
				w.mu.Lock()
				delete(w.cycles, p)
				w.mu.Unlock()
			}()
			w.processAutopilot(ctx, p)
		}()
	}
}

func (w *Worker) processAutopilot(ctx context.Context, project string) {
	b := w.bundle(project)
	if b == nil || !b.Project.Autopilot.Enabled {
		return
	}
	var claim protocol.AutopilotClaim
	got, err := w.api.Do(ctx, "POST", "/api/worker/autopilot/"+project+"/claim", nil, &claim)
	if err != nil {
		w.log.Warn("autopilot claim failed", "project", project, "err", err)
		return
	}
	if !got || claim.Cycle == nil {
		return
	}
	id := claim.Cycle.ID
	w.mu.Lock()
	w.cycles[project] = id
	w.mu.Unlock()
	log := w.log.With("project", project, "cycle", id)
	log.Info("autopilot cycle started", "max", claim.Max)
	res := w.runCycle(ctx, b, claim, log)
	if ctx.Err() != nil {
		log.Info("worker stopping; autopilot cycle abandoned (lease will expire)")
		return
	}
	err = w.postResult(ctx, "/api/worker/autopilot/"+id+"/result", res)
	log.Info("autopilot cycle finished", "findings", len(res.Findings), "err", res.Error, "report_err", err)
}

// CmdOutput is the (truncated, redacted) result of one command.
type CmdOutput struct {
	Name     string
	Command  string
	ExitCode int
	OK       bool
	Duration string
	Output   string
}

// AppInfo describes the application started for the cycle.
type AppInfo struct {
	Enabled bool
	URL     string
	Ready   bool
	Error   string
	Log     string
	E2E     []CmdOutput
}

// promptData is what prompts/autopilot.md is rendered with.
type promptData struct {
	Project  string
	Repo     config.RepoConfig
	Commands []CmdOutput
	App      AppInfo
	Recent   []string
	Focus    []string
	Max      int
}

// cycleEnv is what one cycle needs on this host.
type cycleEnv struct {
	b      *config.Bundle
	sec    *secrets.Resolver
	layout workspace.Layout
	env    *workspace.Env
	runner agent.Runner
	newVCS func(config.RepoConfig, *secrets.Resolver) (vcs.Provider, error)
	log    *slog.Logger
	claim  protocol.AutopilotClaim
	usage  *model.Usage
	cost   float64
	calls  []protocol.UsageRecord
	mu     sync.Mutex
}

func (w *Worker) runCycle(ctx context.Context, b *config.Bundle, claim protocol.AutopilotClaim, log *slog.Logger) (res protocol.AutopilotResult) {
	defer func() {
		if r := recover(); r != nil {
			res = protocol.AutopilotResult{Error: fmt.Sprintf("panic: %v", r)}
		}
	}()
	p := b.Project
	sec, layout, env, err := w.projectDeps(b)
	if err != nil {
		return protocol.AutopilotResult{Error: err.Error()}
	}
	// The discovery agent must never publish anything.
	p.AI.DisallowedTools = append(append([]string{}, p.AI.DisallowedTools...), "Bash(git push:*)")
	runner, err := agent.New(&p, layout, env, sec, w.hostExtras())
	if err != nil {
		return protocol.AutopilotResult{Error: err.Error()}
	}
	ce := &cycleEnv{b: b, sec: sec, layout: layout, env: env, log: log, claim: claim, newVCS: w.NewVCS}
	onUsage := w.noteUsage(p.ID)
	ce.runner = &slotRunner{Runner: runner, slots: w.slots, rep: logSink{log}, onUsage: func(u *model.Usage) {
		onUsage(u)
		ce.mu.Lock()
		c := *u
		ce.usage = &c
		ce.mu.Unlock()
	}}
	remaining := claim.Max
	var summaries []string
	for _, repo := range p.AutopilotRepos() {
		if remaining <= 0 {
			break
		}
		found, summary, err := ce.analyzeRepo(ctx, repo, remaining)
		ce.mu.Lock()
		res.CostUSD, res.Usage, res.Calls = ce.cost, ce.usage, ce.calls
		ce.mu.Unlock()
		if err != nil {
			res.Error = sec.Redact(fmt.Sprintf("repo %s: %v", repo.Name, err))
			res.Summary = sec.Redact(strings.Join(summaries, "\n"))
			return res
		}
		if len(found) > remaining {
			found = found[:remaining]
		}
		remaining -= len(found)
		res.Findings = append(res.Findings, found...)
		if summary != "" {
			summaries = append(summaries, repo.Name+": "+summary)
		}
	}
	res.Summary = sec.Redact(truncateStr(strings.Join(summaries, "\n"), 2000))
	if res.Findings == nil {
		res.Findings = []protocol.AutopilotFinding{}
	}
	return res
}

// analyzeRepo prepares the dedicated workspace, runs the commands and the
// app, then asks the agent for findings.
func (ce *cycleEnv) analyzeRepo(ctx context.Context, repo config.RepoConfig, max int) ([]protocol.AutopilotFinding, string, error) {
	p := &ce.b.Project
	a := p.Autopilot
	dir := filepath.Join(ce.layout.Workspaces(), "autopilot-"+repo.Name)
	if err := ce.prepareWorkspace(ctx, repo, dir); err != nil {
		return nil, "", fmt.Errorf("workspace: %w", err)
	}
	work := dir
	if repo.Subdir != "" {
		work = filepath.Join(dir, repo.Subdir)
	}
	for _, c := range repo.Setup {
		ce.log.Info("autopilot setup", "repo", repo.Name, "cmd", c)
		if out := ce.run(ctx, dir, "setup", c, nil, a.Timeout.D()); !out.OK {
			return nil, "", fmt.Errorf("setup %q failed (exit %d):\n%s", c, out.ExitCode, tailLines(out.Output, 40))
		}
	}
	var outputs []CmdOutput
	for _, name := range p.AutopilotCommands(repo) {
		ce.log.Info("autopilot command", "repo", repo.Name, "cmd", name)
		outputs = append(outputs, ce.run(ctx, work, name, repo.Commands[name], nil, a.Timeout.D()))
	}
	var findings []protocol.AutopilotFinding
	app := AppInfo{}
	if a.App != nil {
		app.Enabled, app.URL = true, a.App.URL
		stop := ce.startApp(ctx, work, a.App, &app)
		defer stop() // always kill the process group, also on error/cancel
		if app.Error != "" {
			findings = append(findings, protocol.AutopilotFinding{
				Title:       "A aplicação não sobe no autopilot (" + repo.Name + ")",
				Briefing:    fmt.Sprintf("## Problema\nO autopilot não conseguiu subir a aplicação a partir de `%s` (branch %s).\n\n## Evidência\n%s\n\n```\n%s\n```\n\n## Proposta\nInvestigar e corrigir a inicialização (`autopilot.app.start`/`ready`).\n\n## Critério de aceite\n`%s` sobe e `%s` responde dentro de %s.", repo.Name, repo.BaseBranch, app.Error, tailLines(app.Log, 60), a.App.Start, a.App.Ready, a.App.ReadyTimeout.D()),
				Category:    "bugs",
				Priority:    "high",
				Fingerprint: "autopilot-app-start-" + repo.Name,
				Repo:        repo.Name,
			})
		}
	}
	data := promptData{Project: p.ID, Repo: repo, Commands: outputs, App: app, Recent: ce.claim.Recent, Focus: a.Focus, Max: max - len(findings)}
	if data.Max <= 0 {
		return findings, "app failed to start", nil
	}
	tmpl := defaultAutopilotPrompt
	if a.PromptFile != "" {
		tmpl = ce.b.Files[a.PromptFile]
	}
	prompt, err := renderPrompt(tmpl, data)
	if err != nil {
		return nil, "", err
	}
	res, err := ce.runner.Run(ctx, agent.Request{
		Prompt: prompt, Dir: work, Model: a.Model, Timeout: a.Timeout.D(),
		SystemPrompt: "You are running in drover autopilot discovery mode. Analyze only: do not modify, commit or push anything. Your final message must be the JSON object requested.",
	}, nil)
	if res != nil {
		ce.mu.Lock()
		ce.cost += res.CostUSD
		ce.calls = append(ce.calls, res.Records("autopilot")...)
		if res.Usage != nil {
			ce.usage = res.Usage
		}
		ce.mu.Unlock()
	}
	if err != nil {
		return nil, "", fmt.Errorf("agent: %w", err)
	}
	parsed, summary, err := ParseFindings(res.Output)
	if err != nil {
		return nil, "", err
	}
	for i := range parsed {
		f := &parsed[i]
		f.Title = ce.sec.Redact(truncateStr(f.Title, 200))
		f.Briefing = ce.sec.Redact(truncateStr(f.Briefing, maxBriefing))
		if f.Repo == "" {
			f.Repo = repo.Name
		}
	}
	return append(findings, parsed...), summary, nil
}

// prepareWorkspace clones/fetches the repo into the dedicated workspace and
// resets it to origin/<base>. Pushing is disabled in the checkout.
func (ce *cycleEnv) prepareWorkspace(ctx context.Context, repo config.RepoConfig, dir string) error {
	newVCS := ce.newVCS
	if newVCS == nil {
		newVCS = vcs.New
	}
	prov, err := newVCS(repo, ce.sec)
	if err != nil {
		return err
	}
	user, pass := prov.GitCredentials()
	g, err := workspace.NewGit(dir, ce.env, user, pass)
	if err != nil {
		return err
	}
	if err := g.EnsureClone(ctx, prov.CloneURL()); err != nil {
		return err
	}
	base := "origin/" + repo.BaseBranch
	for _, args := range [][]string{
		{"checkout", "--force", "--detach", base},
		{"reset", "--hard", base},
		{"clean", "-ffd"},
		{"config", "remote.origin.pushurl", "autopilot-is-read-only://push-disabled"},
	} {
		if _, err := g.Run(ctx, args...); err != nil {
			return err
		}
	}
	return nil
}

// run executes a shell command with the project env; output is redacted
// and truncated.
func (ce *cycleEnv) run(ctx context.Context, dir, name, script string, extra map[string]string, timeout time.Duration) CmdOutput {
	if timeout <= 0 {
		timeout = 45 * time.Minute
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	env := ce.env.Clone()
	for k, v := range extra {
		env.Set(k, v)
	}
	start := time.Now()
	cmd := exec.CommandContext(cctx, "bash", "-o", "pipefail", "-c", script)
	cmd.Dir = dir
	cmd.Env = env.List()
	procgroup.Configure(cmd, 10*time.Second)
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &b, &b
	err := cmd.Run()
	out := CmdOutput{Name: name, Command: script, OK: err == nil, Duration: time.Since(start).Round(time.Second).String(),
		Output: tailLines(ce.sec.Redact(b.String()), outputLines)}
	if err != nil {
		out.ExitCode = -1
		if ee, ok := err.(*exec.ExitError); ok {
			out.ExitCode = ee.ExitCode()
		}
		if cctx.Err() == context.DeadlineExceeded {
			out.Output += fmt.Sprintf("\n[drover: timed out after %s]", timeout)
		}
	}
	return out
}

// syncBuffer is a goroutine-safe output buffer.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.b.Len() > 4<<20 { // keep memory bounded
		tail := s.b.Bytes()[s.b.Len()-(1<<20):]
		s.b = *bytes.NewBuffer(append([]byte(nil), tail...))
	}
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// startApp launches app.start in its own process group, waits for `ready`
// and runs the e2e commands. The returned stop func kills the whole group.
// When `ready` is a URL, it must not answer before app.start runs: otherwise
// a stale process holds the port and we would be testing it, not our app.
func (ce *cycleEnv) startApp(ctx context.Context, dir string, cfg *config.AutopilotApp, info *AppInfo) (stop func()) {
	stop = func() {}
	extra := map[string]string{}
	if cfg.URL != "" {
		extra["APP_URL"] = cfg.URL
	}
	if cfg.Start != "" {
		if ready := strings.TrimSpace(cfg.Ready); isReadyURL(ready) && readyURLAnswers(ctx, ready) {
			ce.log.Warn("autopilot app port busy", "ready", ready)
			info.Error = fmt.Sprintf("ready URL %s already answers before app.start; another process holds the port", ready)
			return stop
		}
		env := ce.env.Clone()
		for k, v := range extra {
			env.Set(k, v)
		}
		cmd := exec.Command("bash", "-o", "pipefail", "-c", cfg.Start)
		cmd.Dir = dir
		cmd.Env = env.List()
		procgroup.Set(cmd)
		logBuf := &syncBuffer{}
		cmd.Stdout, cmd.Stderr = logBuf, logBuf
		if err := cmd.Start(); err != nil {
			info.Error = "could not start the app: " + err.Error()
			return stop
		}
		exited := &procExit{done: make(chan struct{})}
		go func() {
			exited.err = cmd.Wait()
			close(exited.done)
		}()
		var once sync.Once
		stop = func() {
			once.Do(func() {
				procgroup.Term(cmd)
				select {
				case <-exited.done:
				case <-time.After(10 * time.Second):
				}
				// SIGKILL whatever is left in the group (children that ignored
				// SIGTERM or outlived the shell); the group is ours only.
				procgroup.Kill(cmd)
				select {
				case <-exited.done:
				case <-time.After(5 * time.Second):
				}
				info.Log = tailLines(ce.sec.Redact(logBuf.String()), outputLines)
				ce.log.Info("autopilot app stopped")
			})
		}
		ce.log.Info("autopilot app starting", "cmd", cfg.Start)
		if err := ce.waitReady(ctx, dir, cfg, exited, extra); err != nil {
			info.Error = err.Error()
			info.Log = tailLines(ce.sec.Redact(logBuf.String()), outputLines)
			return stop
		}
		info.Log = tailLines(ce.sec.Redact(logBuf.String()), outputLines)
	} else if cfg.Ready != "" {
		if err := ce.waitReady(ctx, dir, cfg, nil, extra); err != nil {
			info.Error = err.Error()
			return stop
		}
	}
	info.Ready = true
	for i, c := range cfg.E2E {
		info.E2E = append(info.E2E, ce.run(ctx, dir, fmt.Sprintf("e2e#%d", i+1), c, extra, ce.b.Project.Autopilot.Timeout.D()))
	}
	return stop
}

// procExit is closed when the app process exits.
type procExit struct {
	done chan struct{}
	err  error
}

// readyProbeTimeout bounds the pre-start probe of a URL-style `ready`.
const readyProbeTimeout = 2 * time.Second

// isReadyURL reports whether `ready` is an http(s) URL rather than a command.
func isReadyURL(ready string) bool {
	ready = strings.TrimSpace(ready)
	return strings.HasPrefix(ready, "http://") || strings.HasPrefix(ready, "https://")
}

// readyURLAnswers reports whether anything answers the ready URL with any
// HTTP response. Transport errors (refused, timeout, TLS...) count as no.
func readyURLAnswers(ctx context.Context, url string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	resp, err := (&http.Client{Timeout: readyProbeTimeout}).Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return true
}

// waitReady polls `ready` (URL returning 2xx, or a command exiting 0). With
// a started app, it must still be alive a moment after `ready` succeeds (a
// port taken by another process would otherwise look ready).
func (ce *cycleEnv) waitReady(ctx context.Context, dir string, cfg *config.AutopilotApp, exited *procExit, extra map[string]string) error {
	timeout := cfg.ReadyTimeout.D()
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	deadline := time.Now().Add(timeout)
	ready := strings.TrimSpace(cfg.Ready)
	isURL := isReadyURL(ready)
	client := &http.Client{Timeout: 5 * time.Second}
	last := ""
	var exitedCh <-chan struct{}
	if exited != nil {
		exitedCh = exited.done
	}
	alive := func() error {
		if exited == nil {
			return nil
		}
		select {
		case <-exited.done:
			return fmt.Errorf("app exited (%v) although %s answered: port in use by another process?", exited.err, ready)
		case <-time.After(time.Second):
			return nil
		}
	}
	for {
		select {
		case <-exitedCh:
			return fmt.Errorf("app exited before becoming ready: %v", exited.err)
		default:
		}
		if isURL {
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ready, nil)
			if resp, err := client.Do(req); err == nil {
				resp.Body.Close()
				if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					return alive()
				}
				last = resp.Status
			} else {
				last = err.Error()
			}
		} else {
			out := ce.run(ctx, dir, "ready", ready, extra, 30*time.Second)
			if out.OK {
				return alive()
			}
			last = tailLines(out.Output, 5)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("app not ready after %s (ready: %s): %s", timeout, ready, last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// ------------------------------------------------------------------ prompt / parsing

func renderPrompt(tmpl string, data promptData) (string, error) {
	t, err := config.ParseAutopilotPrompt(tmpl)
	if err != nil {
		return "", fmt.Errorf("autopilot prompt: %w", err)
	}
	var b strings.Builder
	if err := t.Execute(&b, data); err != nil {
		return "", fmt.Errorf("autopilot prompt: %w", err)
	}
	return b.String(), nil
}

// ParseFindings extracts {"findings":[...]} (or a bare [...]) from the
// agent's final message. Anything else is an error: the cycle fails and
// creates nothing.
func ParseFindings(out string) ([]protocol.AutopilotFinding, string, error) {
	s := strings.TrimSpace(out)
	if i := strings.Index(s, "```json"); i >= 0 {
		rest := s[i+7:]
		if j := strings.Index(rest, "```"); j >= 0 {
			s = strings.TrimSpace(rest[:j])
		}
	}
	var payload struct {
		Findings *[]protocol.AutopilotFinding `json:"findings"`
		Summary  string                       `json:"summary"`
	}
	if start, end := strings.Index(s, "{"), strings.LastIndex(s, "}"); start >= 0 && end > start &&
		(strings.Index(s, "[") < 0 || start < strings.Index(s, "[")) {
		if err := json.Unmarshal([]byte(s[start:end+1]), &payload); err != nil {
			return nil, "", fmt.Errorf("invalid findings JSON: %w", err)
		}
		if payload.Findings == nil {
			return nil, "", fmt.Errorf(`invalid findings JSON: missing "findings" array`)
		}
		return *payload.Findings, payload.Summary, nil
	}
	if start, end := strings.Index(s, "["), strings.LastIndex(s, "]"); start >= 0 && end > start {
		var list []protocol.AutopilotFinding
		if err := json.Unmarshal([]byte(s[start:end+1]), &list); err != nil {
			return nil, "", fmt.Errorf("invalid findings JSON: %w", err)
		}
		return list, "", nil
	}
	return nil, "", fmt.Errorf("no findings JSON in agent output: %s", truncateStr(s, 300))
}

// tailLines keeps the last n lines (and at most outputMaxSize bytes).
func tailLines(s string, n int) string {
	s = strings.TrimRight(s, "\n")
	lines := strings.Split(s, "\n")
	cut := false
	if len(lines) > n {
		lines, cut = lines[len(lines)-n:], true
	}
	out := strings.Join(lines, "\n")
	if len(out) > outputMaxSize {
		out, cut = out[len(out)-outputMaxSize:], true
	}
	if cut {
		out = "[… truncated]\n" + out
	}
	return out
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
