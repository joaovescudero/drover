package agent

import (
	"bufio"
	"bytes"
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
	"github.com/joaovescudero/drover/internal/procgroup"
	"github.com/joaovescudero/drover/internal/workspace"
)

var agentGrace = 10 * time.Second

type ClaudeCode struct {
	cfg    config.AIConfig
	env    *workspace.Env
	redact func(string) string
	mcp    map[string]config.MCPServer
	mcpDir string
}

func (c *ClaudeCode) Run(ctx context.Context, req Request, onEvent func(Event)) (*Result, error) {
	bin := c.cfg.Binary
	if bin == "" {
		bin = "claude"
	}
	args := []string{"-p", "--output-format", "stream-json", "--verbose",
		"--permission-mode", c.cfg.PermissionMode}
	model := req.Model
	if model == "" {
		model = c.cfg.Model
	}
	if model != "" {
		args = append(args, "--model", model)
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
	env := c.env.Clone()
	if req.Dir != "" {
		env.Set(WorkspaceVar, req.Dir)
	}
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

	timeout := req.Timeout
	if timeout == 0 {
		timeout = c.cfg.Timeout.D()
	}
	if timeout == 0 {
		timeout = 90 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	cmd := exec.CommandContext(ctx, bin, args...)
	procgroup.Configure(cmd, agentGrace)
	cmd.Dir = req.Dir
	cmd.Env = env.List()
	cmd.Stdin = strings.NewReader(req.Prompt)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", bin, err)
	}

	res := &Result{Provider: "claude-code", Cumulative: req.SessionID != ""}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	var lastText, resultSubtype string
	var plain []string
	resultLast := false
	for sc.Scan() {
		var m streamMsg
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			if line := strings.TrimSpace(sc.Text()); line != "" {
				plain = append(plain, truncate(line, 300))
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
						emit(onEvent, Event{Kind: "text", Message: c.redact(truncate(t, 2000))})
					}
				case "tool_use":
					emit(onEvent, Event{Kind: "tool", Message: c.redact(part.Name + " " + truncate(string(part.Input), 300))})
				}
			}
		case "rate_limit_event":
			if u := ParseRateLimit(m.RateLimitInfo); u != nil {
				res.Usage = mergeUsage(res.Usage, u)
				emit(onEvent, Event{Kind: "usage", Usage: u})
			}
		case "result":
			res.SessionID = m.SessionID
			res.Output = m.Result
			res.CostUSD = m.TotalCostUSD
			res.Models, res.Measured = resultModels(m, model)
			res.Turns = m.NumTurns
			res.IsError = m.IsError || (m.Subtype != "" && m.Subtype != "success")
			resultSubtype = m.Subtype
			emit(onEvent, Event{Kind: "result", Message: fmt.Sprintf("%s turns=%d cost=$%.4f", m.Subtype, m.NumTurns, m.TotalCostUSD)})
			resultLast = true
		}
	}
	waitErr := cmd.Wait()
	res.Duration = time.Since(start).Round(time.Second).String()
	if res.Output == "" {
		res.Output = lastText
	}
	if resultLast && ctx.Err() == context.DeadlineExceeded {
		waitErr = nil
		res.KeptAtDeadline = true
	} else if ctx.Err() == context.DeadlineExceeded {
		return res, fmt.Errorf("%w after %s", ErrTimeout, timeout)
	}
	if waitErr != nil || res.IsError {
		errOutput := ""
		if res.IsError {
			errOutput = res.Output
		}
		if qe := quotaFailure(res.Usage, errOutput, stderr.String(), strings.Join(plain, "\n")); qe != nil {
			qe.Message = c.redact(qe.Message)
			return res, qe
		}
	}
	if waitErr != nil {
		errOutput := ""
		if res.IsError {
			errOutput = res.Output
		}
		return res, fmt.Errorf("claude exited: %v: %s", waitErr,
			c.redact(exitDetail(stderr.String(), resultSubtype, errOutput, strings.Join(plain, "\n"))))
	}
	if res.IsError {
		return res, fmt.Errorf("agent reported error: %s", c.redact(truncate(res.Output, 1500)))
	}
	return res, nil
}

const maxPlainLines = 20

func exitDetail(stderr, subtype, errOutput, stdoutTail string) string {
	var parts []string
	if s := strings.TrimSpace(stderr); s != "" {
		parts = append(parts, tail(s, 1500))
	}
	if o := strings.TrimSpace(errOutput); o != "" || (subtype != "" && subtype != "success") {
		label := "result"
		if subtype != "" {
			label += " (" + subtype + ")"
		}
		if o != "" {
			label += ": " + truncate(o, 1000)
		}
		parts = append(parts, label)
	}
	if s := strings.TrimSpace(stdoutTail); s != "" {
		parts = append(parts, "stdout: "+tail(s, 500))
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
	data := map[string]string{"Prompt": req.Prompt, "Model": firstNonEmpty(req.Model, c.cfg.Model), "SessionID": req.SessionID}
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
	timeout := firstDuration(req.Timeout, c.cfg.Timeout.D(), 90*time.Minute)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	procgroup.Configure(cmd, agentGrace)
	cmd.Dir = req.Dir
	cmd.Env = c.env.List()
	if !usesPrompt {
		cmd.Stdin = strings.NewReader(req.Prompt)
	}
	var out bytes.Buffer
	pr, pw := io.Pipe()
	cmd.Stdout = io.MultiWriter(&out, pw)
	cmd.Stderr = pw
	go func() {
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			emit(onEvent, Event{Kind: "text", Message: c.redact(truncate(sc.Text(), 1000))})
		}
	}()
	err := cmd.Run()
	pw.Close()
	res := &Result{Provider: "command", Output: strings.TrimSpace(out.String()), Duration: time.Since(start).Round(time.Second).String()}
	if ctx.Err() == context.DeadlineExceeded {
		return res, fmt.Errorf("%w after %s", ErrTimeout, timeout)
	}
	if err != nil {
		return res, fmt.Errorf("agent command failed: %w", err)
	}
	return res, nil
}

func emit(f func(Event), e Event) {
	if f != nil {
		f(e)
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

func firstDuration(v ...time.Duration) time.Duration {
	for _, d := range v {
		if d > 0 {
			return d
		}
	}
	return 0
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
