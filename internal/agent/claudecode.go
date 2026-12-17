package agent

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"sort"
	"strings"
	"text/template"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/procgroup"
	"github.com/joaovescudero/drover/internal/textutil"
	"github.com/joaovescudero/drover/internal/workspace"
)

var agentGrace = procgroup.DefaultGrace

type ClaudeCode struct {
	cfg    config.AIConfig
	env    *workspace.Env
	redact func(string) string
	mcp    map[string]config.MCPServer
	mcpDir string
}

func (c *ClaudeCode) Run(ctx context.Context, req Request, onEvent func(Event)) (*Result, error) {
	bin := cmp.Or(c.cfg.Binary, DefaultBinary)
	args := []string{"-p", "--output-format", "stream-json", "--verbose",
		"--permission-mode", c.cfg.PermissionMode}
	modelName := cmp.Or(req.Model, c.cfg.Model)
	if modelName != "" {
		args = append(args, "--model", modelName)
	}
	if c.cfg.FallbackModel != "" {
		args = append(args, "--fallback-model", c.cfg.FallbackModel)
	}
	if req.SessionID != "" {
		args = append(args, "--resume", req.SessionID)
	}
	tools := req.AllowedTools
	if len(tools) == 0 {
		tools = c.cfg.AllowedTools
	}
	if len(tools) > 0 {
		args = append(args, "--allowedTools", strings.Join(tools, ","))
	}
	if len(c.cfg.DisallowedTools) > 0 {
		args = append(args, "--disallowedTools", strings.Join(c.cfg.DisallowedTools, ","))
	}
	for _, d := range req.AddDirs {
		args = append(args, "--add-dir", d)
	}
	if sp := strings.TrimSpace(req.SystemPrompt); sp != "" {
		args = append(args, "--append-system-prompt", sp)
	}
	env := agentEnv(c.env, req)
	if len(c.mcp) > 0 {
		lookup := func(k string) (string, bool) {
			v := env.Get(k)
			return v, v != ""
		}
		path, err := writeMCPConfig(c.mcp, c.mcpDir, req.Dir, lookup)
		if err != nil {
			return nil, fmt.Errorf("mcp config: %w", err)
		}
		args = append(args, "--mcp-config", path)
	}
	args = append(args, c.cfg.ExtraArgs...)

	p := newAgentProc(ctx, c.cfg, req, env, append([]string{bin}, args...))
	defer p.cancel()
	p.Stdin = strings.NewReader(req.Prompt)
	stdout, err := p.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	p.Stderr = &stderr
	if err := p.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", bin, err)
	}

	res := &Result{Provider: config.ProviderClaudeCode, Cumulative: req.SessionID != ""}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	var lastText, resultSubtype string
	var plain []string
	resultLast := false
	for sc.Scan() {
		var m streamMsg
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			if line := strings.TrimSpace(sc.Text()); line != "" {
				plain = append(plain, textutil.Truncate(line, 300))
				if len(plain) > maxPlainLines {
					plain = plain[1:]
				}
			}
			continue
		}
		switch m.Type {
		case "system":
			if m.SessionID != "" {
				res.SessionID = m.SessionID
			}
		case "assistant":
			resultLast = false
			for _, part := range m.Message.Content {
				switch part.Type {
				case "text":
					if t := strings.TrimSpace(part.Text); t != "" {
						lastText = t
						emit(onEvent, Event{Kind: EventText, Message: c.redact(textutil.Truncate(t, 2000))})
					}
				case "tool_use":
					emit(onEvent, Event{Kind: EventTool, Message: c.redact(part.Name + " " + textutil.Truncate(string(part.Input), 300))})
				}
			}
		case "rate_limit_event":
			if u := parseRateLimit(m.RateLimitInfo); u != nil {
				res.Usage = model.MergeUsage(res.Usage, u)
				emit(onEvent, Event{Kind: EventUsage, Usage: u})
			}
		case "result":
			res.SessionID = m.SessionID
			res.Output = m.Result
			res.CostUSD = m.TotalCostUSD
			res.Models, res.Measured = resultModels(m, modelName)
			res.Turns = m.NumTurns
			res.IsError = m.IsError || (m.Subtype != "" && m.Subtype != "success")
			resultSubtype = m.Subtype
			emit(onEvent, Event{Kind: EventResult, Message: fmt.Sprintf("%s turns=%d cost=$%.4f", m.Subtype, m.NumTurns, m.TotalCostUSD)})
			resultLast = true
		}
	}
	io.Copy(io.Discard, stdout)
	waitErr := p.Wait()
	res.Duration = p.duration()
	if res.Output == "" {
		res.Output = lastText
	}
	if p.timedOut() {
		if !resultLast {
			return res, p.errTimeout()
		}
		waitErr = nil
		res.KeptAtDeadline = true
	}
	if waitErr == nil && !res.IsError {
		return res, nil
	}
	errOutput := ""
	if res.IsError {
		errOutput = res.Output
	}
	if qe := quotaFailure(res.Usage, errOutput, stderr.String(), strings.Join(plain, "\n")); qe != nil {
		qe.Message = c.redact(qe.Message)
		return res, qe
	}
	if waitErr != nil {
		return res, fmt.Errorf("claude exited: %v: %s", waitErr,
			c.redact(exitDetail(stderr.String(), resultSubtype, errOutput, strings.Join(plain, "\n"))))
	}
	return res, fmt.Errorf("agent reported error: %s", c.redact(textutil.Truncate(res.Output, 1500)))
}

const maxPlainLines = 20

func exitDetail(stderr, subtype, errOutput, stdoutTail string) string {
	var parts []string
	if s := strings.TrimSpace(stderr); s != "" {
		parts = append(parts, textutil.Tail(s, 1500))
	}
	if o := strings.TrimSpace(errOutput); o != "" || (subtype != "" && subtype != "success") {
		label := "result"
		if subtype != "" {
			label += " (" + subtype + ")"
		}
		if o != "" {
			label += ": " + textutil.Truncate(o, 1000)
		}
		parts = append(parts, label)
	}
	if s := strings.TrimSpace(stdoutTail); s != "" {
		parts = append(parts, "stdout: "+textutil.Tail(s, 500))
	}
	if len(parts) == 0 {
		return "(no output on stderr/stdout)"
	}
	return strings.Join(parts, " | ")
}

type streamMsg struct {
	Type          string                     `json:"type"`
	Subtype       string                     `json:"subtype"`
	SessionID     string                     `json:"session_id"`
	Result        string                     `json:"result"`
	IsError       bool                       `json:"is_error"`
	NumTurns      int                        `json:"num_turns"`
	TotalCostUSD  float64                    `json:"total_cost_usd"`
	Usage         *tokenUsage                `json:"usage"`
	ModelUsage    map[string]modelUsageEntry `json:"modelUsage"`
	RateLimitInfo json.RawMessage            `json:"rate_limit_info"`
	Message       struct {
		Content []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
	} `json:"message"`
}

type Command struct {
	cfg    config.AIConfig
	env    *workspace.Env
	redact func(string) string
}

func (c *Command) Run(ctx context.Context, req Request, onEvent func(Event)) (*Result, error) {
	data := map[string]string{"Prompt": req.Prompt, "Model": cmp.Or(req.Model, c.cfg.Model), "SessionID": req.SessionID}
	var argv []string
	usesPrompt := false
	for _, a := range c.cfg.Command {
		if strings.Contains(a, ".Prompt") {
			usesPrompt = true
		}
		t, err := template.New("arg").Parse(a)
		if err != nil {
			return nil, err
		}
		var b strings.Builder
		if err := t.Execute(&b, data); err != nil {
			return nil, err
		}
		argv = append(argv, b.String())
	}
	p := newAgentProc(ctx, c.cfg, req, agentEnv(c.env, req), argv)
	defer p.cancel()
	if !usesPrompt {
		p.Stdin = strings.NewReader(req.Prompt)
	}
	var out bytes.Buffer
	pr, pw := io.Pipe()
	p.Stdout = io.MultiWriter(&out, pw)
	p.Stderr = pw
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			emit(onEvent, Event{Kind: EventText, Message: c.redact(textutil.Truncate(sc.Text(), 1000))})
		}
		io.Copy(io.Discard, pr)
	}()
	err := p.Run()
	pw.Close()
	<-done
	res := &Result{Provider: config.ProviderCommand, Output: strings.TrimSpace(out.String()), Duration: p.duration()}
	if p.timedOut() {
		return res, p.errTimeout()
	}
	if err != nil {
		return res, fmt.Errorf("agent command failed: %s", c.redact(err.Error()))
	}
	return res, nil
}

const defaultTimeout = 90 * time.Minute

type agentProc struct {
	*exec.Cmd
	ctx     context.Context
	cancel  context.CancelFunc
	timeout time.Duration
	start   time.Time
}

func newAgentProc(ctx context.Context, cfg config.AIConfig, req Request, env *workspace.Env, argv []string) *agentProc {
	timeout := cmp.Or(req.Timeout, cfg.Timeout.D(), defaultTimeout)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	procgroup.Configure(cmd, agentGrace)
	cmd.Dir, cmd.Env = req.Dir, env.List()
	return &agentProc{Cmd: cmd, ctx: ctx, cancel: cancel, timeout: timeout, start: time.Now()}
}

func (p *agentProc) timedOut() bool { return p.ctx.Err() == context.DeadlineExceeded }

func (p *agentProc) errTimeout() error { return fmt.Errorf("%w after %s", ErrTimeout, p.timeout) }

func (p *agentProc) duration() string { return time.Since(p.start).Round(time.Second).String() }

func agentEnv(base *workspace.Env, req Request) *workspace.Env {
	env := base.Clone()
	if req.Dir != "" {
		env.Set(WorkspaceVar, req.Dir)
	}
	return env
}

func emit(f func(Event), e Event) {
	if f != nil {
		f(e)
	}
}

type tokenUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
}

type modelUsageEntry struct {
	InputTokens              int64   `json:"inputTokens"`
	OutputTokens             int64   `json:"outputTokens"`
	CacheReadInputTokens     int64   `json:"cacheReadInputTokens"`
	CacheCreationInputTokens int64   `json:"cacheCreationInputTokens"`
	CostUSD                  float64 `json:"costUSD"`
}

func resultModels(m streamMsg, requested string) ([]ModelUsage, bool) {
	if len(m.ModelUsage) > 0 {
		names := make([]string, 0, len(m.ModelUsage))
		for n := range m.ModelUsage {
			names = append(names, n)
		}
		sort.Strings(names)
		out := make([]ModelUsage, 0, len(names))
		for _, n := range names {
			u := m.ModelUsage[n]
			out = append(out, ModelUsage{Model: n, InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
				CacheReadTokens: u.CacheReadInputTokens, CacheWriteTokens: u.CacheCreationInputTokens, CostUSD: u.CostUSD})
		}
		return out, true
	}
	if m.Usage != nil {
		u := m.Usage
		return []ModelUsage{{Model: requested, InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
			CacheReadTokens: u.CacheReadInputTokens, CacheWriteTokens: u.CacheCreationInputTokens, CostUSD: m.TotalCostUSD}}, true
	}
	return nil, m.TotalCostUSD > 0
}
