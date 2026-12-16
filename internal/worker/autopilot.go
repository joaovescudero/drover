package worker

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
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
	"github.com/joaovescudero/drover/internal/textutil"
	"github.com/joaovescudero/drover/internal/vcs"
	"github.com/joaovescudero/drover/internal/workspace"
)

const (
	outputLines   = 200
	outputMaxSize = 24000
	probeEvery    = time.Hour
	maxBriefing   = 20000
)

func (w *Worker) noteUsage(project string) func(*model.Usage) {
	return func(u *model.Usage) {
		if u == nil {
			return
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if cur := w.usage[project]; cur == nil || !u.At.Before(cur.At) {
			c := *model.MergeUsage(cur, u)
			w.usage[project] = &c
		}
	}
}

func (w *Worker) quotaGate(project string) func() (bool, string) {
	return func() (bool, string) {
		now := time.Now()
		w.mu.Lock()
		st := w.quota[w.quotaSubs[project]]
		var readings []*model.Usage
		if st != nil {
			readings = append(readings, st.Usage)
			for p, u := range w.usage {
				if b := w.bundles[p]; b != nil && b.Project.SubscriptionID() == st.Subscription {
					readings = append(readings, u)
				}
			}
		}
		w.mu.Unlock()
		if st == nil {
			return false, ""
		}
		q := quota.Evaluate(quota.Input{Subscription: st.Subscription, Caps: st.Caps, Usage: model.FoldUsage(readings), Spent: st.Spent, SpentUnknown: st.SpentUnknown, Now: now})
		return q.Blocked, q.Message()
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

func (w *Worker) syncUsageProbes(ctx context.Context, projects []string) {
	if w.draining() {
		return
	}
	for _, p := range projects {
		if w.cycles.passes.has(p) {
			continue
		}
		w.mu.Lock()
		if time.Since(w.probes[p]) < probeEvery {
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
			case out != nil && out.Usage.Rejected():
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

func (w *Worker) restorePingResults(rs map[string]protocol.PingResult) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for p, r := range rs {
		if _, ok := w.pingResults[p]; !ok {
			w.pingResults[p] = r
		}
	}
}

func (w *Worker) runPing(ctx context.Context, project string) (*agent.Result, error) {
	b := w.bundle(project)
	if b == nil {
		return nil, fmt.Errorf("project %s not loaded on this worker", project)
	}
	return w.askAgent(ctx, b, w.log.With("project", project), "Reply with OK.", 2*time.Minute)
}

func (w *Worker) syncAutopilot(ctx context.Context, due []string) {
	for _, p := range due {
		w.startPass(ctx, &w.cycles, p, func(ctx context.Context) { w.processAutopilot(ctx, p) })
	}
}

func (w *Worker) processAutopilot(ctx context.Context, project string) {
	b := w.bundle(project)
	if b == nil || !b.Project.Autopilot.Enabled {
		return
	}
	var claim protocol.AutopilotClaim
	if !w.claim(ctx, &w.cycles, project, &claim) || claim.Cycle == nil {
		return
	}
	id := claim.Cycle.ID
	w.work(ctx, &w.cycles, id, project, func() (any, []any) {
		log := w.log.With("project", project, "cycle", id)
		log.Info("autopilot cycle started", "max", claim.Max)
		res := w.runCycle(ctx, b, claim, log)
		if ctx.Err() != nil {
			log.Info("worker stopping; autopilot cycle abandoned (lease will expire)")
			return nil, nil
		}
		return res, []any{"findings", len(res.Findings), "result_err", res.Error}
	})
}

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
	p.AI.DisallowedTools = append(append([]string{}, p.AI.DisallowedTools...), agent.GitPushTool)
	ce := &cycleEnv{b: b, sec: sec, layout: layout, env: env, log: log, claim: claim, newVCS: w.newVCS}
	ce.runner, err = w.newAgent(&p, layout, env, sec, w.hostExtras(), logSink{log}, func(u *model.Usage) {
		ce.mu.Lock()
		c := *u
		ce.usage = &c
		ce.mu.Unlock()
	})
	if err != nil {
		return protocol.AutopilotResult{Error: err.Error()}
	}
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
	res.Summary = sec.Redact(textutil.Truncate(strings.Join(summaries, "\n"), 2000))
	if res.Findings == nil {
		res.Findings = []protocol.AutopilotFinding{}
	}
	return res
}

func (ce *cycleEnv) analyzeRepo(ctx context.Context, repo config.RepoConfig, max int) ([]protocol.AutopilotFinding, string, error) {
	p := &ce.b.Project
	a := p.Autopilot
	dir := ce.layout.AutopilotCheckout(repo.Name)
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
	var outputs []config.CommandOutput
	for _, name := range p.AutopilotCommands(repo) {
		ce.log.Info("autopilot command", "repo", repo.Name, "cmd", name)
		outputs = append(outputs, ce.run(ctx, work, name, repo.Commands[name], nil, a.Timeout.D()))
	}
	var findings []protocol.AutopilotFinding
	app := config.AppStatus{}
	if a.App != nil {
		app.Enabled, app.URL = true, a.App.URL
		stop := ce.startApp(ctx, work, a.App, &app)
		defer stop()
		if app.Error != "" {
			findings = append(findings, protocol.AutopilotFinding{
				Title:       "The application does not start in autopilot (" + repo.Name + ")",
				Briefing:    fmt.Sprintf("## Problem\nThe autopilot could not start the application from `%s` (branch %s).\n\n## Evidence\n%s\n\n```\n%s\n```\n\n## Proposal\nInvestigate and fix the startup (`autopilot.app.start`/`ready`).\n\n## Acceptance criteria\n`%s` starts and `%s` responds within %s.", repo.Name, repo.BaseBranch, app.Error, tailLines(app.Log, 60), a.App.Start, a.App.Ready, a.App.ReadyTimeout.D()),
				Category:    "bugs",
				Priority:    "high",
				Fingerprint: "autopilot-app-start-" + repo.Name,
				Repo:        repo.Name,
			})
		}
	}
	data := config.AutopilotPrompt{Project: p.ID, Repo: repo, Commands: outputs, App: app, Recent: ce.claim.Recent, Focus: a.Focus, Max: max - len(findings)}
	if data.Max <= 0 {
		return findings, "app failed to start", nil
	}
	prompt, err := config.RenderAutopilotPrompt(ce.b.AutopilotPromptTemplate(), data)
	if err != nil {
		return nil, "", fmt.Errorf("autopilot prompt: %w", err)
	}
	res, err := ce.runner.Run(ctx, agent.Request{
		Prompt: prompt, Dir: work, Model: a.Model, Timeout: a.Timeout.D(),
		SystemPrompt: "You are running in drover autopilot discovery mode. Analyze only: do not modify, commit or push anything. Your final message must be the JSON object requested.",
	}, nil)
	if res != nil {
		ce.mu.Lock()
		ce.cost += res.CostUSD
		ce.calls = append(ce.calls, res.Records(protocol.StepAutopilot)...)
		if res.Usage != nil {
			ce.usage = res.Usage
		}
		ce.mu.Unlock()
	}
	if err != nil {
		return nil, "", fmt.Errorf("agent: %w", err)
	}
	parsed, summary, err := parseFindings(res.Output)
	if err != nil {
		return nil, "", err
	}
	for i := range parsed {
		f := &parsed[i]
		f.Title = ce.sec.Redact(textutil.Truncate(f.Title, 200))
		f.Briefing = ce.sec.Redact(textutil.Truncate(f.Briefing, maxBriefing))
		if f.Repo == "" {
			f.Repo = repo.Name
		}
	}
	return append(findings, parsed...), summary, nil
}

func (ce *cycleEnv) prepareWorkspace(ctx context.Context, repo config.RepoConfig, dir string) error {
	prov, err := ce.newVCS(repo, ce.sec)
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

func (ce *cycleEnv) run(ctx context.Context, dir, name, script string, extra map[string]string, timeout time.Duration) config.CommandOutput {
	start := time.Now()
	res, err := workspace.Shell{Dir: dir, Script: script, Env: ce.env, Extra: extra, Timeout: timeout}.Run(ctx)
	out := config.CommandOutput{Name: name, Command: script, OK: err == nil, Duration: time.Since(start).Round(time.Second).String(),
		Output: tailLines(ce.sec.Redact(res), outputLines)}
	if err != nil {
		out.ExitCode = -1
		if ee, ok := err.(*exec.ExitError); ok {
			out.ExitCode = ee.ExitCode()
		}
	}
	return out
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.b.Len() > 4<<20 {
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

func (ce *cycleEnv) startApp(ctx context.Context, dir string, cfg *config.AutopilotApp, info *config.AppStatus) (stop func()) {
	stop = func() {}
	extra := map[string]string{}
	if cfg.URL != "" {
		extra["APP_URL"] = cfg.URL
	}
	if cfg.Start != "" {
		if ready := cfg.ReadyURL(); ready != "" && readyURLAnswers(ctx, ready) {
			ce.log.Warn("autopilot app port busy", "ready", ready)
			info.Error = fmt.Sprintf("ready URL %s already answers before app.start; another process holds the port", ready)
			return stop
		}
		cmd := workspace.Shell{Dir: dir, Script: cfg.Start, Env: ce.env, Extra: extra}.Command(ctx)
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
				procgroup.Stop(cmd, exited.done, procgroup.DefaultGrace)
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

type procExit struct {
	done chan struct{}
	err  error
}

const readyProbeTimeout = 2 * time.Second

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

func (ce *cycleEnv) waitReady(ctx context.Context, dir string, cfg *config.AutopilotApp, exited *procExit, extra map[string]string) error {
	timeout := cfg.ReadyTimeout.D()
	deadline := time.Now().Add(timeout)
	ready := strings.TrimSpace(cfg.Ready)
	var req *http.Request
	if u := cfg.ReadyURL(); u != "" {
		var err error
		if req, err = http.NewRequestWithContext(ctx, http.MethodGet, u, nil); err != nil {
			return fmt.Errorf("autopilot.app.ready: %w", err)
		}
	}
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
		if req != nil {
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

func parseFindings(out string) ([]protocol.AutopilotFinding, string, error) {
	p, err := textutil.DecodeJSON[findingsPayload](out)
	if errors.Is(err, textutil.ErrNoJSON) {
		return nil, "", fmt.Errorf("no findings JSON in agent output: %s", textutil.Truncate(strings.TrimSpace(out), 300))
	}
	if err != nil {
		return nil, "", fmt.Errorf("invalid findings JSON: %w", err)
	}
	return p.findings, p.summary, nil
}

type findingsPayload struct {
	findings []protocol.AutopilotFinding
	summary  string
}

func (p *findingsPayload) UnmarshalJSON(b []byte) error {
	if b[0] == '[' {
		return json.Unmarshal(b, &p.findings)
	}
	var obj struct {
		Findings *[]protocol.AutopilotFinding `json:"findings"`
		Summary  string                       `json:"summary"`
	}
	if err := json.Unmarshal(b, &obj); err != nil {
		return err
	}
	if obj.Findings == nil {
		return errors.New(`missing "findings" array`)
	}
	p.findings, p.summary = *obj.Findings, obj.Summary
	return nil
}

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
