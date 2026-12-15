// Package agent runs AI coding agents (Claude Code, or any CLI) as
// subprocesses with a project-scoped provider login and environment.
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

// ErrTimeout is wrapped by the error of an agent that ran past its timeout
// ("agent timed out after 1h30m0s"). The engine turns it into a step
// failure: running out of time is a failure of the work, not a bug.
var ErrTimeout = errors.New("agent timed out")

// Request is a single agent invocation.
type Request struct {
	Prompt       string
	Dir          string // working directory
	Model        string // override project model
	SessionID    string // resume a previous session (continue context)
	SystemPrompt string // appended system prompt
	AllowedTools []string
	AddDirs      []string // extra dirs the agent may read (e.g. downloaded attachments)
	Timeout      time.Duration
}

// Result is what the agent produced.
type Result struct {
	Output    string  `json:"output"` // final assistant message
	SessionID string  `json:"session_id"`
	CostUSD   float64 `json:"cost_usd"`
	Turns     int     `json:"turns"`
	IsError   bool    `json:"is_error"`
	Duration  string  `json:"duration"`
	Usage     *Usage  `json:"usage,omitempty"` // latest quota reading seen during the run
	// Provider is the runner that made the call (claude-code, command).
	Provider string `json:"provider,omitempty"`
	// Models is the call's consumption per model; empty when the provider
	// reports none (see Measured).
	Models []ModelUsage `json:"models,omitempty"`
	// Measured is true when the provider reported tokens and price.
	Measured bool `json:"measured,omitempty"`
	// KeptAtDeadline is true when the step deadline stopped an agent that
	// had already emitted a result and Output is that result. The agent may
	// have ended its turn waiting on a background task, so Output can be a
	// progress note instead of its answer.
	KeptAtDeadline bool `json:"kept_at_deadline,omitempty"`
	// Cumulative is true when CostUSD and Models are the session's running
	// totals (a resumed Claude Code session) rather than this call's share:
	// subtract the totals the session had before (Subtract).
	Cumulative bool `json:"cumulative,omitempty"`
}

// SessionTotal is a session's running consumption after a call.
type SessionTotal struct {
	CostUSD float64      `json:"cost_usd"`
	Models  []ModelUsage `json:"models,omitempty"`
}

// Total is the session's running consumption this result reports.
func (r *Result) Total() SessionTotal {
	return SessionTotal{CostUSD: r.CostUSD, Models: append([]ModelUsage(nil), r.Models...)}
}

// Subtract turns a cumulative result into this call's share, given the
// totals the session had before it. A total that went down (another session,
// a reset) is taken as the call's own.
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

// ModelUsage is one model's share of an agent call.
type ModelUsage struct {
	Model            string  `json:"model"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	CostUSD          float64 `json:"cost_usd"`
}

// Records turns a call's result into usage records for step (one per
// model, or one unmeasured record when the provider reported nothing).
// It returns nil for a nil result.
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

// Event is a streamed progress line (tool use, assistant text...).
type Event struct {
	Kind    string // text | tool | result | stderr | usage
	Message string
	Usage   *Usage // Kind == "usage"
}

// Runner runs an agent.
type Runner interface {
	Run(ctx context.Context, req Request, onEvent func(Event)) (*Result, error)
}

// New builds the runner for a project. Every project gets its own provider
// credentials: CLAUDE_CONFIG_DIR is per project (so `claude /login` is per
// company subscription), or an OAuth token / API key from its secrets file.
func New(p *config.Project, layout workspace.Layout, env *workspace.Env, sec *secrets.Resolver, extra ...Extras) (Runner, error) {
	var ex Extras
	for _, x := range extra {
		ex.Skills = append(ex.Skills, x.Skills...)
		if x.SkillsCache != "" {
			ex.SkillsCache = x.SkillsCache
		}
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
	// Never inherit provider credentials from anywhere but the project.
	e.Unset("ANTHROPIC_API_KEY").Unset("CLAUDE_CODE_OAUTH_TOKEN").Unset("DROVER_GIT_PASS")
	switch p.AI.Provider {
	case "claude-code":
		cfgDir := claudeConfigDir(p, layout)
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
		// Host MCP servers come first; the project's own (ai.mcp_servers with
		// the dashboard's on top) win on a name clash.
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
		// External entries come from their cache here; one not fetched yet
		// leaves the skills as they are, for the run's first step to fetch
		// and install them all (SyncSkills).
		skills, err := mergeSkills(context.Background(), ex, p.Skills, ProjectSkillsCache(layout), cachedOnly, nil)
		if err == nil {
			if err := installSkills(cfgDir, skills); err != nil {
				return nil, fmt.Errorf("install skills: %w", err)
			}
		} else if !errors.Is(err, errNotCached) {
			return nil, err
		}
		return &ClaudeCode{cfg: p.AI, env: e, redact: sec.Redact, mcp: mcp, mcpDir: layout.Root}, nil
	case "command":
		return &Command{cfg: p.AI, env: e, redact: sec.Redact}, nil
	}
	return nil, fmt.Errorf("unknown ai provider %q", p.AI.Provider)
}

// claudeConfigDir is the project's CLAUDE_CONFIG_DIR.
func claudeConfigDir(p *config.Project, layout workspace.Layout) string {
	if p.AI.ConfigDir != "" {
		return p.AI.ConfigDir
	}
	return layout.ClaudeDir()
}
