package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/workspace"
)

var ErrTimeout = errors.New("agent timed out")

type Request struct {
	Prompt       string
	Dir          string
	Model        string
	SessionID    string
	SystemPrompt string
	AllowedTools []string
	AddDirs      []string
	Timeout      time.Duration
}

type Result struct {
	Output         string       `json:"output"`
	SessionID      string       `json:"session_id"`
	CostUSD        float64      `json:"cost_usd"`
	Turns          int          `json:"turns"`
	IsError        bool         `json:"is_error"`
	Duration       string       `json:"duration"`
	Usage          *Usage       `json:"usage,omitempty"`
	Provider       string       `json:"provider,omitempty"`
	Models         []ModelUsage `json:"models,omitempty"`
	Measured       bool         `json:"measured,omitempty"`
	KeptAtDeadline bool         `json:"kept_at_deadline,omitempty"`
	Cumulative     bool         `json:"cumulative,omitempty"`
}

type SessionTotal struct {
	CostUSD float64      `json:"cost_usd"`
	Models  []ModelUsage `json:"models,omitempty"`
}

func (r *Result) Total() SessionTotal {
	return SessionTotal{CostUSD: r.CostUSD, Models: append([]ModelUsage(nil), r.Models...)}
}

func (r *Result) Subtract(prev SessionTotal) {
	if !r.Cumulative || r.CostUSD < prev.CostUSD {
		return
	}
	r.CostUSD -= prev.CostUSD
	before := map[string]ModelUsage{}
	for _, m := range prev.Models {
		before[m.Model] = m
	}
	for i, m := range r.Models {
		b, ok := before[m.Model]
		if !ok || m.CostUSD < b.CostUSD {
			continue
		}
		r.Models[i] = ModelUsage{Model: m.Model, InputTokens: max(m.InputTokens-b.InputTokens, 0),
			OutputTokens: max(m.OutputTokens-b.OutputTokens, 0), CacheReadTokens: max(m.CacheReadTokens-b.CacheReadTokens, 0),
			CacheWriteTokens: max(m.CacheWriteTokens-b.CacheWriteTokens, 0), CostUSD: m.CostUSD - b.CostUSD}
	}
	r.Cumulative = false
}

type ModelUsage struct {
	Model            string  `json:"model"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	CostUSD          float64 `json:"cost_usd"`
}

func (r *Result) Records(step string) []protocol.UsageRecord {
	if r == nil {
		return nil
	}
	at := time.Now().UTC()
	if !r.Measured || len(r.Models) == 0 {
		return []protocol.UsageRecord{{ID: usageID(), Step: step, Provider: r.Provider,
			CostUSD: r.CostUSD, Measured: r.Measured, At: at}}
	}
	out := make([]protocol.UsageRecord, 0, len(r.Models))
	for _, m := range r.Models {
		out = append(out, protocol.UsageRecord{ID: usageID(), Step: step, Provider: r.Provider, Model: m.Model,
			InputTokens: m.InputTokens, OutputTokens: m.OutputTokens, CacheReadTokens: m.CacheReadTokens,
			CacheWriteTokens: m.CacheWriteTokens, CostUSD: m.CostUSD, Measured: true, At: at})
	}
	return out
}

func usageID() string {
	b := make([]byte, 12)
	rand.Read(b)
	return hex.EncodeToString(b)
}

type Event struct {
	Kind    string
	Message string
	Usage   *Usage
}

type Runner interface {
	Run(ctx context.Context, req Request, onEvent func(Event)) (*Result, error)
}

func New(p *config.Project, layout workspace.Layout, env *workspace.Env, sec *secrets.Resolver, extra ...Extras) (Runner, error) {
	var ex Extras
	for _, x := range extra {
		ex.Skills = append(ex.Skills, x.Skills...)
		for k, v := range x.MCPServers {
			if ex.MCPServers == nil {
				ex.MCPServers = map[string]config.MCPServer{}
			}
			ex.MCPServers[k] = v
		}
	}
	e := env.Clone()
	for k, v := range p.AI.Env {
		e.Set(k, v)
	}
	e.Unset("ANTHROPIC_API_KEY").Unset("CLAUDE_CODE_OAUTH_TOKEN").Unset("DROVER_GIT_PASS")
	switch p.AI.Provider {
	case "claude-code":
		cfgDir := p.AI.ConfigDir
		if cfgDir == "" {
			cfgDir = layout.ClaudeDir()
		}
		e.Set("CLAUDE_CONFIG_DIR", cfgDir)
		if p.AI.OAuthToken != "" {
			v, err := sec.Resolve(p.AI.OAuthToken)
			if err != nil {
				return nil, err
			}
			e.Set("CLAUDE_CODE_OAUTH_TOKEN", v)
		}
		if p.AI.APIKey != "" {
			v, err := sec.Resolve(p.AI.APIKey)
			if err != nil {
				return nil, err
			}
			e.Set("ANTHROPIC_API_KEY", v)
		}
		servers := map[string]config.MCPServer{}
		for k, v := range ex.MCPServers {
			servers[k] = v
		}
		for k, v := range p.AI.MCPServers {
			servers[k] = v
		}
		mcp, err := resolveMCP(servers, sec)
		if err != nil {
			return nil, err
		}
		if err := installSkills(cfgDir, projectSkills(ex.Skills, p.Skills)); err != nil {
			return nil, fmt.Errorf("install skills: %w", err)
		}
		return &ClaudeCode{cfg: p.AI, env: e, redact: sec.Redact, mcp: mcp, mcpDir: layout.Root}, nil
	case "command":
		return &Command{cfg: p.AI, env: e, redact: sec.Redact}, nil
	}
	return nil, fmt.Errorf("unknown ai provider %q", p.AI.Provider)
}

func projectSkills(host []Skill, project []config.Skill) []Skill {
	if len(project) == 0 {
		return host
	}
	own := map[string]bool{}
	var out []Skill
	for _, s := range project {
		if s.Disabled || own[s.Name] {
			continue
		}
		own[s.Name] = true
		out = append(out, Skill{Name: s.Name, Description: s.Description, Body: s.Body})
	}
	for _, s := range host {
		if !own[s.Name] {
			out = append(out, s)
		}
	}
	return out
}
