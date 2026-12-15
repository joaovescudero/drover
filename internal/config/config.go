// Package config defines project and workflow configuration.
//
// A project lives in its own directory:
//
//	projects/<id>/project.yaml      tracker, repos, AI provider, hosts
//	projects/<id>/workflow.yaml     default workflow (more *.workflow.yaml allowed)
//	projects/<id>/prompts/*.md      prompt templates referenced by workflows
//
// The control plane owns these files and ships the whole directory to workers
// as a bundle. Secret values are never stored here, only references
// (secret:NAME) that each worker resolves against its local secrets file.
package config

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	_ "time/tzdata" // ai.ping.tz is validated (and used) on hosts that may lack zoneinfo

	"github.com/joaovescudero/drover/internal/quota"

	"gopkg.in/yaml.v3"
)

// Project is the full, isolated configuration of one company/project.
type Project struct {
	ID        string            `yaml:"id" json:"id"`
	Name      string            `yaml:"name" json:"name"`
	Tracker   TrackerConfig     `yaml:"tracker" json:"tracker"`
	Repos     []RepoConfig      `yaml:"repos" json:"repos"`
	AI        AIConfig          `yaml:"ai" json:"ai"`
	Hosts     []string          `yaml:"hosts" json:"hosts"` // worker names allowed to run this project; empty = any
	Workflow  string            `yaml:"workflow" json:"workflow"`
	Intake    IntakeConfig      `yaml:"intake" json:"intake"`
	Git       GitConfig         `yaml:"git" json:"git"`
	Env       map[string]string `yaml:"env" json:"env"`               // non-secret env for shell/agent steps
	SecretEnv []string          `yaml:"secret_env" json:"secret_env"` // secret names exported to shell/agent steps; "NAME?" = only when the host has it
	Isolation IsolationConfig   `yaml:"isolation" json:"isolation"`
	Ingest    IngestConfig      `yaml:"ingest" json:"ingest"`
	Knowledge KnowledgeConfig   `yaml:"knowledge" json:"knowledge"`
	// Autopilot continuously tests the repo and creates improvement tasks.
	Autopilot AutopilotConfig `yaml:"autopilot" json:"autopilot"`
	// ExternalWrites controls what may be written to external systems
	// (Jira, GitHub, Bitbucket). Anything blocked is kept internal only.
	ExternalWrites ExternalWrites `yaml:"external_writes" json:"external_writes"`
	// Health are host checks run before the listed steps; a failing check is
	// repaired (exclusively, while no other run on the worker is inside those
	// steps) instead of reaching the agent's fix steps.
	Health []HealthCheck `yaml:"health" json:"health,omitempty"`
	// HostSetup installs what the project needs on a worker host (CLIs, MCP
	// binaries…), before the first step a run executes there.
	HostSetup []HostSetup `yaml:"host_setup" json:"host_setup,omitempty"`
	// Queues: parent tasks whose sub-tasks run in dependency order.
	Queues QueuesConfig `yaml:"queues" json:"queues"`
	// Skills come only from the server-side project settings (SettingsFile),
	// never from project.yaml; disabled ones are already filtered out.
	Skills []Skill `yaml:"-" json:"skills,omitempty"`
}

// QueuesConfig tunes task queues (sub-tasks run in "blocked by" order).
type QueuesConfig struct {
	// HoldLabels keep a sub-task out of the queue's flow while the task has
	// any of them (e.g. needs-info): the item is "held" until the label goes.
	HoldLabels []string `yaml:"hold_labels" json:"hold_labels,omitempty"`
}

// HealthCheck is one host environment check (exit 0 = healthy).
type HealthCheck struct {
	Name    string   `yaml:"name" json:"name"`
	Check   string   `yaml:"check" json:"check"`
	Repair  string   `yaml:"repair" json:"repair,omitempty"`
	Steps   []string `yaml:"steps" json:"steps"`               // step ids that need it
	Wait    Duration `yaml:"wait" json:"wait,omitempty"`       // keep trying this long (default 15m)
	Timeout Duration `yaml:"timeout" json:"timeout,omitempty"` // per check/repair command (default 5m)
	// OS and Hosts limit where the check applies (empty = everywhere): OS
	// matches the worker's GOOS (darwin, linux…), Hosts its worker name. A
	// worker outside them runs the steps without the check.
	OS    []string `yaml:"os" json:"os,omitempty"`
	Hosts []string `yaml:"hosts" json:"hosts,omitempty"`
}

// HostSetup is one host dependency of the project. Before a run executes its
// first step on a worker, each entry that applies there is made present:
// with Check, Run only when Check fails (and Check must pass after it);
// without Check, Run once per worker and per content of the entry.
type HostSetup struct {
	Name    string   `yaml:"name" json:"name"`
	Check   string   `yaml:"check" json:"check,omitempty"`     // exit 0 = already installed
	Run     string   `yaml:"run" json:"run"`                   // installs it (idempotent)
	Timeout Duration `yaml:"timeout" json:"timeout,omitempty"` // per command (default 15m)
	// OS and Hosts limit where it applies (empty = everywhere), as in health.
	OS    []string `yaml:"os" json:"os,omitempty"`
	Hosts []string `yaml:"hosts" json:"hosts,omitempty"`
}

// AppliesTo reports whether the entry runs on a worker with this name and GOOS.
func (h HostSetup) AppliesTo(worker, goos string) bool {
	return appliesTo(h.OS, h.Hosts, worker, goos)
}

func appliesTo(oses, hosts []string, worker, goos string) bool {
	return (len(oses) == 0 || slices.Contains(oses, goos)) &&
		(len(hosts) == 0 || slices.Contains(hosts, worker) || slices.Contains(hosts, "*"))
}

// knownGOOS is every GOOS `go tool dist list` knows; health os values must be
// one of them (exact, lowercase) so a typo can't silently disable a check.
var knownGOOS = []string{"aix", "android", "darwin", "dragonfly", "freebsd", "illumos", "ios", "js",
	"linux", "netbsd", "openbsd", "plan9", "solaris", "wasip1", "windows"}

// AppliesTo reports whether the check runs on a worker with this name and GOOS.
func (h HealthCheck) AppliesTo(worker, goos string) bool {
	return appliesTo(h.OS, h.Hosts, worker, goos)
}

// Kinds of external writes.
const (
	WriteTaskCreate   = "task_create"   // ingest creates tasks in the tracker
	WriteTaskComments = "task_comments" // comments on tasks (questions, refined spec, tracker.comment)
	WriteTaskFields   = "task_fields"   // title/description edits (task.update sync: description)
	WriteTaskLabels   = "task_labels"   // adding/removing labels (GitHub label actions, ingest labels)
	WriteTaskStatus   = "task_status"   // status transitions, close/reopen, assign, project status
	WritePRComments   = "pr_comments"   // PR comments, review replies, AI review posts
)

// WriteKinds lists every kind, in display order.
var WriteKinds = []string{WriteTaskCreate, WriteTaskComments, WriteTaskFields, WriteTaskLabels, WriteTaskStatus, WritePRComments}

// ExternalWrites is the per-project policy for writing to external systems.
// Opening and merging the pull request itself is always allowed: without it
// there is no delivery.
//
//	external_writes:
//	  mode: internal          # all (default) | internal: start from everything blocked
//	  task_status: true       # then allow individual kinds
type ExternalWrites struct {
	Mode         string `yaml:"mode" json:"mode"`
	TaskCreate   *bool  `yaml:"task_create" json:"task_create,omitempty"`
	TaskComments *bool  `yaml:"task_comments" json:"task_comments,omitempty"`
	TaskFields   *bool  `yaml:"task_fields" json:"task_fields,omitempty"`
	TaskLabels   *bool  `yaml:"task_labels" json:"task_labels,omitempty"`
	TaskStatus   *bool  `yaml:"task_status" json:"task_status,omitempty"`
	PRComments   *bool  `yaml:"pr_comments" json:"pr_comments,omitempty"`
}

// Allow reports whether a kind of external write is permitted.
func (w ExternalWrites) Allow(kind string) bool {
	var v *bool
	switch kind {
	case WriteTaskCreate:
		v = w.TaskCreate
	case WriteTaskComments:
		v = w.TaskComments
	case WriteTaskFields:
		v = w.TaskFields
	case WriteTaskLabels:
		v = w.TaskLabels
	case WriteTaskStatus:
		v = w.TaskStatus
	case WritePRComments:
		v = w.PRComments
	}
	if v != nil {
		return *v
	}
	return w.Mode != "internal"
}

// Summary returns kind -> allowed for every kind.
func (w ExternalWrites) Summary() map[string]bool {
	m := map[string]bool{}
	for _, k := range WriteKinds {
		m[k] = w.Allow(k)
	}
	return m
}

// TrackerConfig configures where tasks come from.
type TrackerConfig struct {
	Type    string `yaml:"type" json:"type"` // jira | github_issues | none
	BaseURL string `yaml:"base_url" json:"base_url"`
	Email   string `yaml:"email" json:"email"` // jira user email (ref allowed)
	Token   string `yaml:"token" json:"token"` // secret ref
	// Query: JQL for jira; for github_issues a search qualifier string
	// appended to "repo:owner/repo is:issue is:open" (e.g. "assignee:@me label:ai").
	Query  string `yaml:"query" json:"query"`
	Owner  string `yaml:"owner" json:"owner"` // github_issues
	Repo   string `yaml:"repo" json:"repo"`   // github_issues
	APIURL string `yaml:"api_url" json:"api_url"`
	// Transitions maps logical names (in_progress, in_review, done...) to the
	// tracker status/transition name (github_issues: "label:x", "-label:x",
	// "close"). The optional "closed" key is applied when the operator closes
	// a failed run (e.g. Jira "Won't Do", GitHub "close,-label:in-progress");
	// without it closing only comments on the task.
	Transitions map[string]string `yaml:"transitions" json:"transitions"`
	Create      CreateConfig      `yaml:"create" json:"create"`
}

// CreateConfig are defaults for tasks created by ingest.
type CreateConfig struct {
	ProjectKey string   `yaml:"project_key" json:"project_key"` // jira project key
	IssueType  string   `yaml:"issue_type" json:"issue_type"`   // jira issue type (default Task)
	Labels     []string `yaml:"labels" json:"labels"`           // added to every created task (make them match intake.query)
	Assignee   string   `yaml:"assignee" json:"assignee"`       // github login or "@me"; jira accountId or "@me"
}

// IngestConfig enables the briefing inbox for a project.
type IngestConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// StartRun creates a run for the new task right away (pending or queued
	// per intake.auto_start) instead of waiting for intake to find it.
	StartRun bool `yaml:"start_run" json:"start_run"`
	// ReviewSpec stops every Inbox run (Task.Origin "ingest") after the
	// refined spec is saved (task.update) until the user approves it, asks
	// for changes or rejects it. nil = true.
	ReviewSpec *bool `yaml:"review_spec" json:"review_spec,omitempty"`
	// RefineStep is the workflow step that receives the user's feedback when
	// they ask for changes on the spec (default "refine").
	RefineStep string `yaml:"refine_step" json:"refine_step"`
}

// ReviewSpecEnabled reports whether Inbox runs stop for the spec review.
func (c IngestConfig) ReviewSpecEnabled() bool { return c.ReviewSpec == nil || *c.ReviewSpec }

// KnowledgeConfig are documentation sources used for task refinement.
type KnowledgeConfig struct {
	Confluence *ConfluenceConfig `yaml:"confluence" json:"confluence"`
}

// ConfluenceConfig is a Confluence Cloud site (often the same Atlassian
// account/token as Jira).
type ConfluenceConfig struct {
	BaseURL string   `yaml:"base_url" json:"base_url"` // https://site.atlassian.net
	Email   string   `yaml:"email" json:"email"`
	Token   string   `yaml:"token" json:"token"`
	Spaces  []string `yaml:"spaces" json:"spaces"` // restrict search to these space keys
}

// RepoConfig is one repository the project can work on.
type RepoConfig struct {
	Name       string `yaml:"name" json:"name"`
	Type       string `yaml:"type" json:"type"`   // github | bitbucket
	Owner      string `yaml:"owner" json:"owner"` // github org/user, bitbucket workspace
	Repo       string `yaml:"repo" json:"repo"`
	BaseBranch string `yaml:"base_branch" json:"base_branch"`
	// BaseBranches are the other branches a run may be based on and open its
	// PR against (glob patterns, e.g. "release/*"), besides BaseBranch. A run
	// moves to one when an agent step with `set_base` names it or when someone
	// retargets the run's PR on the host.
	BaseBranches []string    `yaml:"base_branches" json:"base_branches,omitempty"`
	APIURL       string      `yaml:"api_url" json:"api_url"`
	Token        string      `yaml:"token" json:"token"`       // secret ref (PAT / Bitbucket API token)
	Username     string      `yaml:"username" json:"username"` // API/basic-auth user (bitbucket: atlassian email), ref allowed
	GitUser      string      `yaml:"git_user" json:"git_user"` // HTTPS git username (default x-access-token / bitbucket: x-bitbucket-api-token-auth)
	Match        MatchConfig `yaml:"match" json:"match"`
	Setup        []string    `yaml:"setup" json:"setup"` // commands run after clone/branch creation
	Workflow     string      `yaml:"workflow" json:"workflow"`
	Subdir       string      `yaml:"subdir" json:"subdir"` // monorepo: default working dir for agents
	// Commands are named shell commands usable from workflows as
	// {{.Repo.commands.test}} (e.g. test, lint, typecheck).
	Commands map[string]string `yaml:"commands" json:"commands"`
}

// AllowsBase reports whether a run of this repo may be based on branch:
// BaseBranch itself or a match of one of the BaseBranches patterns.
func (r RepoConfig) AllowsBase(branch string) bool {
	if branch == "" || strings.HasPrefix(branch, "-") || strings.Contains(branch, "..") {
		return false
	}
	if branch == r.BaseBranch {
		return true
	}
	for _, p := range r.BaseBranches {
		if ok, _ := path.Match(p, branch); ok {
			return true
		}
	}
	return false
}

// MatchConfig routes a task to a repository (multi-repo trackers).
type MatchConfig struct {
	Default    bool     `yaml:"default" json:"default"`
	Labels     []string `yaml:"labels" json:"labels"`
	Components []string `yaml:"components" json:"components"`
	TitleRegex string   `yaml:"title_regex" json:"title_regex"`
}

// MCPServer is one MCP server in Claude Code's --mcp-config format.
type MCPServer struct {
	Type    string            `yaml:"type" json:"type,omitempty"` // stdio (default) | http | sse
	Command string            `yaml:"command" json:"command,omitempty"`
	Args    []string          `yaml:"args" json:"args,omitempty"`
	Env     map[string]string `yaml:"env" json:"env,omitempty"`
	URL     string            `yaml:"url" json:"url,omitempty"`
	Headers map[string]string `yaml:"headers" json:"headers,omitempty"`
}

var mcpNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// ValidateMCPServers checks names and required fields; field prefixes errors
// (ai.mcp_servers in project.yaml, mcp_servers in worker settings).
func ValidateMCPServers(field string, servers map[string]MCPServer) error {
	for name, m := range servers {
		if !mcpNameRe.MatchString(name) {
			return fmt.Errorf("%s: name %q invalid (letters, digits, - _)", field, name)
		}
		switch m.Type {
		case "", "stdio":
			if m.Command == "" {
				return fmt.Errorf("%s.%s: command is required", field, name)
			}
		case "http", "sse":
			if m.URL == "" {
				return fmt.Errorf("%s.%s: url is required", field, name)
			}
		default:
			return fmt.Errorf("%s.%s: type must be stdio, http or sse", field, name)
		}
	}
	return nil
}

// AIConfig is the agent provider for this project. Each project has its own
// provider credentials (e.g. its own Claude subscription login).
type AIConfig struct {
	Provider        string            `yaml:"provider" json:"provider"` // claude-code | command
	Binary          string            `yaml:"binary" json:"binary"`
	Model           string            `yaml:"model" json:"model"`
	FallbackModel   string            `yaml:"fallback_model" json:"fallback_model"`
	ConfigDir       string            `yaml:"config_dir" json:"config_dir"`   // CLAUDE_CONFIG_DIR (default <data>/projects/<id>/claude)
	OAuthToken      string            `yaml:"oauth_token" json:"oauth_token"` // secret ref -> CLAUDE_CODE_OAUTH_TOKEN (from `claude setup-token`)
	APIKey          string            `yaml:"api_key" json:"api_key"`         // secret ref -> ANTHROPIC_API_KEY
	PermissionMode  string            `yaml:"permission_mode" json:"permission_mode"`
	AllowedTools    []string          `yaml:"allowed_tools" json:"allowed_tools"`
	DisallowedTools []string          `yaml:"disallowed_tools" json:"disallowed_tools"`
	SystemPrompt    string            `yaml:"system_prompt" json:"system_prompt"` // appended system prompt (file path in bundle or inline)
	ExtraArgs       []string          `yaml:"extra_args" json:"extra_args"`
	Command         []string          `yaml:"command" json:"command"` // provider=command: argv, {{.Prompt}} {{.PromptFile}} {{.Model}} templated
	Env             map[string]string `yaml:"env" json:"env"`
	Timeout         Duration          `yaml:"timeout" json:"timeout"`
	// MCPServers are extra MCP servers given to the agent (claude-code), by
	// name. Values in env/headers may be secret refs (secret:NAME, file:,
	// osenv:), resolved on the worker; ${VAR} is expanded by Claude Code.
	MCPServers map[string]MCPServer `yaml:"mcp_servers" json:"mcp_servers,omitempty"`
	// Subscription is the plan this project's login is on. The usage page
	// sets the API-price estimate of its calls against MonthlyUSD prorated
	// to the date range. Projects sharing one login share an ID (default:
	// the project ID).
	Subscription *Subscription `yaml:"subscription" json:"subscription,omitempty"`
	// Ping sends a minimal prompt to the subscription at fixed times so its
	// 5h window starts (and resets) when it suits (claude-code login only).
	Ping *PingConfig `yaml:"ping" json:"ping,omitempty"`
	// Quota caps the use of the subscription/login: drover stops
	// starting runs and holds the next agent step of running ones while a
	// cap is reached. Projects sharing a subscription share the smallest cap.
	Quota *QuotaConfig `yaml:"quota" json:"quota,omitempty"`
}

// QuotaConfig is ai.quota. Zero (or absent) = no cap.
type QuotaConfig struct {
	Max5hPct float64 `yaml:"max_5h_pct" json:"max_5h_pct"` // 5-hour window, % used
	Max7dPct float64 `yaml:"max_7d_pct" json:"max_7d_pct"` // 7-day window, % used
	// BudgetUSDPerDay is the fallback for logins that report no % (api_key,
	// provider: command): USD spent in the last 24h by the subscription.
	BudgetUSDPerDay float64 `yaml:"budget_usd_per_day" json:"budget_usd_per_day"`
}

// QuotaCaps is ai.quota as caps (zero value when not set).
func (p *Project) QuotaCaps() quota.Caps {
	q := p.AI.Quota
	if q == nil {
		return quota.Caps{}
	}
	return quota.Caps{Max5hPct: q.Max5hPct, Max7dPct: q.Max7dPct, BudgetUSDPerDay: q.BudgetUSDPerDay}
}

func (p *Project) validateQuota() error {
	q := p.AI.Quota
	if q == nil {
		return nil
	}
	for _, f := range []struct {
		name string
		v    float64
	}{{"max_5h_pct", q.Max5hPct}, {"max_7d_pct", q.Max7dPct}} {
		if f.v < 0 || f.v > 100 {
			return fmt.Errorf("ai.quota.%s: must be in (0,100] (0 or absent = no cap), got %g", f.name, f.v)
		}
	}
	if q.BudgetUSDPerDay < 0 {
		return fmt.Errorf("ai.quota.budget_usd_per_day: must be >= 0, got %g", q.BudgetUSDPerDay)
	}
	return nil
}

// SubscriptionID is the id of the login this project uses: projects sharing
// it share quota (and pings). Default: the project id.
func (p *Project) SubscriptionID() string {
	if s := p.AI.Subscription; s != nil && s.ID != "" {
		return s.ID
	}
	return p.ID
}

// PingConfig schedules pings of the subscription (ai.ping).
type PingConfig struct {
	Enabled bool     `yaml:"enabled" json:"enabled"`
	Times   []string `yaml:"times" json:"times"` // HH:MM in TZ
	TZ      string   `yaml:"tz" json:"tz"`       // IANA name; default UTC
	// SkipIfActive (default true) skips a scheduled ping while the 5h window
	// is already open: pinging then does not move the reset, only spends quota.
	SkipIfActive *bool `yaml:"skip_if_active" json:"skip_if_active,omitempty"`
}

// SkipActive reports skip_if_active (default true).
func (c *PingConfig) SkipActive() bool { return c == nil || c.SkipIfActive == nil || *c.SkipIfActive }

// Location loads TZ (UTC when empty).
func (c *PingConfig) Location() (*time.Location, error) {
	if c == nil || c.TZ == "" {
		return time.UTC, nil
	}
	return time.LoadLocation(c.TZ)
}

// ParseClock parses "HH:MM" (00:00-23:59).
func ParseClock(s string) (h, m int, ok bool) {
	if len(s) != 5 || s[2] != ':' {
		return 0, 0, false
	}
	for _, i := range []int{0, 1, 3, 4} {
		if s[i] < '0' || s[i] > '9' {
			return 0, 0, false
		}
	}
	h, m = int(s[0]-'0')*10+int(s[1]-'0'), int(s[3]-'0')*10+int(s[4]-'0')
	return h, m, h < 24 && m < 60
}

// CanPing reports whether the project's login has a 5h window to ping: a
// claude-code subscription login, not an API key.
func (p *Project) CanPing() bool { return p.AI.Provider == "claude-code" && p.AI.APIKey == "" }

func (p *Project) validatePing() error {
	c := p.AI.Ping
	if c == nil {
		return nil
	}
	seen := map[string]bool{}
	for i, t := range c.Times {
		if _, _, ok := ParseClock(t); !ok {
			return fmt.Errorf("ai.ping.times[%d]: want HH:MM", i)
		}
		if seen[t] {
			return fmt.Errorf("ai.ping.times[%d]: duplicate %s", i, t)
		}
		seen[t] = true
	}
	if c.TZ != "" {
		// "Local" would follow each host's clock: only IANA names are allowed.
		if _, err := time.LoadLocation(c.TZ); err != nil || c.TZ == "Local" {
			return fmt.Errorf("ai.ping.tz: unknown time zone %q (want an IANA name, e.g. America/Sao_Paulo)", c.TZ)
		}
	}
	if c.Enabled {
		if p.AI.Provider != "claude-code" {
			return fmt.Errorf("ai.ping.enabled requires ai.provider: claude-code")
		}
		if p.AI.APIKey != "" {
			return fmt.Errorf("ai.ping.enabled requires a subscription login (remove ai.api_key)")
		}
		if len(c.Times) == 0 {
			return fmt.Errorf("ai.ping.times: at least one time is required when enabled")
		}
	}
	return nil
}

// Subscription is a provider plan with a flat monthly fee.
type Subscription struct {
	ID         string  `yaml:"id" json:"id"`
	MonthlyUSD float64 `yaml:"monthly_usd" json:"monthly_usd"`
}

// IntakeConfig controls automatic task discovery.
type IntakeConfig struct {
	Enabled       bool     `yaml:"enabled" json:"enabled"`
	Interval      Duration `yaml:"interval" json:"interval"`
	MaxConcurrent int      `yaml:"max_concurrent" json:"max_concurrent"` // runs actively working (not parked on CI/review/approval)
	AutoStart     bool     `yaml:"auto_start" json:"auto_start"`         // false: runs wait in "pending" until started from dashboard/CLI
}

// GitConfig is the identity used for commits in this project.
type GitConfig struct {
	AuthorName  string `yaml:"author_name" json:"author_name"`
	AuthorEmail string `yaml:"author_email" json:"author_email"`
	SigningKey  string `yaml:"signing_key" json:"signing_key"`
}

// IsolationConfig controls how strongly subprocesses are isolated.
type IsolationConfig struct {
	// Home: "real" keeps $HOME (toolchains work out of the box); "project"
	// points $HOME to <data>/projects/<id>/home for full separation.
	Home string `yaml:"home" json:"home"`
	// PassEnv lists host env vars forwarded to subprocesses besides the
	// minimal base set (PATH, LANG, TERM, SHELL, USER, TMPDIR...).
	PassEnv []string `yaml:"pass_env" json:"pass_env"`
}

// Workflow is a customizable pipeline of steps.
type Workflow struct {
	Name  string         `yaml:"name" json:"name"`
	Vars  map[string]any `yaml:"vars" json:"vars"`
	Steps []Step         `yaml:"steps" json:"steps"`
}

// Step is a single workflow step. Execution is sequential unless Next /
// OnFailure jump elsewhere; MaxVisits bounds fix loops.
type Step struct {
	ID              string         `yaml:"id" json:"id"`
	Name            string         `yaml:"name" json:"name"`
	Type            string         `yaml:"type" json:"type"`
	When            string         `yaml:"when" json:"when"` // template; step skipped unless it renders "true"
	With            map[string]any `yaml:"with" json:"with"`
	Next            string         `yaml:"next" json:"next"`             // step id to go to on success (default: following step); "end" finishes
	OnFailure       string         `yaml:"on_failure" json:"on_failure"` // step id on failure (default: fail run)
	OnBlocked       string         `yaml:"on_blocked" json:"on_blocked"` // agent steps: step id when the agent reports blocked (default: on_failure)
	OnNoCode        string         `yaml:"on_no_code" json:"on_no_code"` // agent steps: step id when the agent reports no_code (repo untouched, checked against the base)
	MaxVisits       int            `yaml:"max_visits" json:"max_visits"` // loop guard; default engine.DefaultMaxVisits
	ContinueOnError bool           `yaml:"continue_on_error" json:"continue_on_error"`
	Timeout         Duration       `yaml:"timeout" json:"timeout"`
	Retries         int            `yaml:"retries" json:"retries"`
}

// Duration is a time.Duration that (un)marshals as "5m", "1h30m".
type Duration time.Duration

func (d Duration) D() time.Duration { return time.Duration(d) }

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	if n.Value == "" {
		return nil
	}
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: invalid duration %q", n.Line, n.Value)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		var n int64
		if err2 := json.Unmarshal(b, &n); err2 != nil {
			return err
		}
		*d = Duration(n)
		return nil
	}
	if s == "" {
		return nil
	}
	v, err := time.ParseDuration(s)
	*d = Duration(v)
	return err
}

// Bundle is a fully loaded project: config, workflows and raw files (prompts).
type Bundle struct {
	Project   Project              `json:"project"`
	Workflows map[string]*Workflow `json:"workflows"`
	Files     map[string]string    `json:"files"` // every file of the project dir, path relative to it
	Version   string               `json:"version"`
}

var idRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,40}$`)

// warnedSettingsFile logs the ignored SettingsFile once per process (projects
// are reloaded every few seconds).
var warnedSettingsFile atomic.Bool

// LoadBundle loads a project from a filesystem rooted at the project dir.
func LoadBundle(fsys fs.FS) (*Bundle, error) {
	files := map[string]string{}
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") && p != "." {
				return fs.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(p, ".env") || strings.HasPrefix(d.Name(), ".") {
			return nil // never ship anything that looks like secrets
		}
		if p == SettingsFile {
			// Reserved: settings come only from the server's database.
			if !warnedSettingsFile.Swap(true) {
				slog.Warn("ignoring reserved file in project dir (settings come from the dashboard)", "file", SettingsFile)
			}
			return nil
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		files[p] = string(b)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return BundleFromFiles(files)
}

// BundleFromFiles parses a bundle from an in-memory file map.
func BundleFromFiles(files map[string]string) (*Bundle, error) {
	raw, ok := files["project.yaml"]
	if !ok {
		return nil, fmt.Errorf("project.yaml not found")
	}
	b := &Bundle{Files: files, Workflows: map[string]*Workflow{}}
	if err := strictUnmarshal([]byte(raw), &b.Project); err != nil {
		return nil, fmt.Errorf("project.yaml: %w", err)
	}
	p := &b.Project
	applyProjectDefaults(p)
	if raw, ok := files[SettingsFile]; ok {
		ps, err := ParseProjectSettings(raw)
		if err != nil {
			return nil, err
		}
		ApplyProjectSettings(p, ps)
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	if err := p.validateAutopilot(files); err != nil {
		return nil, err
	}
	for name, content := range files {
		if path.Dir(name) != "." || !(name == "workflow.yaml" || strings.HasSuffix(name, ".workflow.yaml")) {
			continue
		}
		var wf Workflow
		if err := strictUnmarshal([]byte(content), &wf); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if wf.Name == "" {
			wf.Name = strings.TrimSuffix(strings.TrimSuffix(name, ".yaml"), ".workflow")
		}
		if err := wf.Validate(files); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		b.Workflows[name] = &wf
	}
	if err := validateHealthSteps(p, b.Workflows); err != nil {
		return nil, err
	}
	refs := []string{p.Workflow}
	for _, r := range p.Repos {
		if r.Workflow != "" {
			refs = append(refs, r.Workflow)
		}
	}
	for _, ref := range refs {
		wf, ok := b.Workflows[ref]
		if !ok {
			return nil, fmt.Errorf("workflow %q referenced but not found", ref)
		}
		// "Request changes" on the Inbox spec review jumps back to this step.
		if p.Ingest.Enabled && p.Ingest.ReviewSpecEnabled() && wf.StepIndex(p.Ingest.RefineStep) < 0 {
			return nil, fmt.Errorf("%s: ingest.refine_step %q not found (set ingest.refine_step or ingest.review_spec: false)", ref, p.Ingest.RefineStep)
		}
	}
	b.Version = hashFiles(files)
	return b, nil
}

// validateHealthSteps rejects a health step id that is in no workflow of the
// bundle (the check would never run).
func validateHealthSteps(p *Project, wfs map[string]*Workflow) error {
	ids := map[string]bool{}
	for _, wf := range wfs {
		for _, st := range wf.Steps {
			ids[st.ID] = true
		}
	}
	for _, h := range p.Health {
		for _, id := range h.Steps {
			if !ids[id] {
				return fmt.Errorf("health %s: unknown step %q", h.Name, id)
			}
		}
	}
	return nil
}

// WorkflowFor returns the workflow used for a repo (repo override or project default).
func (b *Bundle) WorkflowFor(repo string) *Workflow {
	for _, r := range b.Project.Repos {
		if r.Name == repo && r.Workflow != "" {
			return b.Workflows[r.Workflow]
		}
	}
	return b.Workflows[b.Project.Workflow]
}

// Repo returns the repo config by name.
func (p *Project) Repo(name string) (*RepoConfig, bool) {
	for i := range p.Repos {
		if p.Repos[i].Name == name {
			return &p.Repos[i], true
		}
	}
	return nil, false
}

// AllowsHost reports whether a worker may run this project.
func (p *Project) AllowsHost(worker string) bool {
	if len(p.Hosts) == 0 {
		return true
	}
	for _, h := range p.Hosts {
		if h == worker || h == "*" {
			return true
		}
	}
	return false
}

func applyProjectDefaults(p *Project) {
	if p.Name == "" {
		p.Name = p.ID
	}
	if p.Workflow == "" {
		p.Workflow = "workflow.yaml"
	}
	if p.AI.Provider == "" {
		p.AI.Provider = "claude-code"
	}
	if p.AI.PermissionMode == "" {
		p.AI.PermissionMode = "bypassPermissions"
	}
	if p.Intake.Interval == 0 {
		p.Intake.Interval = Duration(5 * time.Minute)
	}
	if p.Intake.MaxConcurrent == 0 {
		p.Intake.MaxConcurrent = 2
	}
	if p.Isolation.Home == "" {
		p.Isolation.Home = "real"
	}
	if p.Tracker.Type == "" {
		p.Tracker.Type = "none"
	}
	if p.Ingest.RefineStep == "" {
		p.Ingest.RefineStep = "refine"
	}
	applyAutopilotDefaults(&p.Autopilot)
	for i := range p.Repos {
		r := &p.Repos[i]
		if r.BaseBranch == "" {
			r.BaseBranch = "main"
		}
		if r.Name == "" {
			r.Name = r.Repo
		}
		if len(p.Repos) == 1 {
			r.Match.Default = true
		}
	}
}

// Validate checks the project config.
func (p *Project) Validate() error {
	if !idRe.MatchString(p.ID) {
		return fmt.Errorf("project id %q invalid (lowercase letters, digits, - _)", p.ID)
	}
	switch p.Tracker.Type {
	case "jira":
		if p.Tracker.BaseURL == "" || p.Tracker.Token == "" || p.Tracker.Email == "" {
			return fmt.Errorf("tracker jira requires base_url, email and token")
		}
	case "github_issues":
		if p.Tracker.Owner == "" || p.Tracker.Repo == "" || p.Tracker.Token == "" {
			return fmt.Errorf("tracker github_issues requires owner, repo and token")
		}
	case "none":
		if p.Ingest.Enabled {
			return fmt.Errorf("ingest requires a tracker")
		}
	default:
		return fmt.Errorf("unknown tracker type %q", p.Tracker.Type)
	}
	if p.UsesIngest() && p.Tracker.Type == "jira" && p.Tracker.Create.ProjectKey == "" {
		return fmt.Errorf("ingest on jira requires tracker.create.project_key")
	}
	if c := p.Knowledge.Confluence; c != nil && (c.BaseURL == "" || c.Email == "" || c.Token == "") {
		return fmt.Errorf("knowledge.confluence requires base_url, email and token")
	}
	if len(p.Repos) == 0 {
		return fmt.Errorf("at least one repo is required")
	}
	seen := map[string]bool{}
	for _, r := range p.Repos {
		if seen[r.Name] {
			return fmt.Errorf("duplicate repo name %q", r.Name)
		}
		seen[r.Name] = true
		if r.Type != "github" && r.Type != "bitbucket" {
			return fmt.Errorf("repo %s: type must be github or bitbucket", r.Name)
		}
		if r.Owner == "" || r.Repo == "" || r.Token == "" {
			return fmt.Errorf("repo %s: owner, repo and token are required", r.Name)
		}
		if r.Match.TitleRegex != "" {
			if _, err := regexp.Compile(r.Match.TitleRegex); err != nil {
				return fmt.Errorf("repo %s: title_regex: %w", r.Name, err)
			}
		}
		for _, b := range r.BaseBranches {
			if _, err := path.Match(b, ""); err != nil || b == "" {
				return fmt.Errorf("repo %s: base_branches: invalid pattern %q", r.Name, b)
			}
		}
	}
	switch p.AI.Provider {
	case "claude-code":
	case "command":
		if len(p.AI.Command) == 0 {
			return fmt.Errorf("ai provider command requires ai.command")
		}
	default:
		return fmt.Errorf("unknown ai provider %q", p.AI.Provider)
	}
	if sub := p.AI.Subscription; sub != nil && (sub.MonthlyUSD < 0 || sub.MonthlyUSD > 100000) {
		return fmt.Errorf("ai.subscription.monthly_usd must be between 0 and 100000")
	}
	if err := ValidateMCPServers("ai.mcp_servers", p.AI.MCPServers); err != nil {
		return err
	}
	if err := p.validatePing(); err != nil {
		return err
	}
	if err := p.validateQuota(); err != nil {
		return err
	}
	healthSeen := map[string]bool{}
	for i, h := range p.Health {
		if h.Name == "" || healthSeen[h.Name] {
			return fmt.Errorf("health[%d]: name is required and must be unique", i)
		}
		healthSeen[h.Name] = true
		if strings.TrimSpace(h.Check) == "" || len(h.Steps) == 0 {
			return fmt.Errorf("health %s: check and steps are required", h.Name)
		}
		for _, o := range h.OS {
			if !slices.Contains(knownGOOS, o) {
				return fmt.Errorf("health %s: unknown os %q (GOOS: %s)", h.Name, o, strings.Join(knownGOOS, ", "))
			}
		}
	}
	setupSeen := map[string]bool{}
	for i, h := range p.HostSetup {
		if h.Name == "" || setupSeen[h.Name] {
			return fmt.Errorf("host_setup[%d]: name is required and must be unique", i)
		}
		setupSeen[h.Name] = true
		if strings.TrimSpace(h.Run) == "" {
			return fmt.Errorf("host_setup %s: run is required", h.Name)
		}
		for _, o := range h.OS {
			if !slices.Contains(knownGOOS, o) {
				return fmt.Errorf("host_setup %s: unknown os %q (GOOS: %s)", h.Name, o, strings.Join(knownGOOS, ", "))
			}
		}
	}
	switch p.ExternalWrites.Mode {
	case "", "all", "internal":
	default:
		return fmt.Errorf("external_writes.mode must be all or internal")
	}
	switch p.Isolation.Home {
	case "real", "project":
	default:
		return fmt.Errorf("isolation.home must be real or project")
	}
	return p.validateAutopilot(nil)
}

// KnownStepTypes lists every step type the engine supports.
var KnownStepTypes = map[string]bool{
	"agent": true, "shell": true, "approval": true, "log": true, "set": true,
	"workspace.prepare": true, "git.commit_push": true, "git.sync_base": true, "queue.propose": true,
	"tracker.transition": true, "tracker.comment": true,
	"vcs.open_pr": true, "vcs.wait_checks": true, "vcs.wait_review": true,
	"vcs.comment": true, "vcs.reply_comments": true, "vcs.merge": true,
	"ask": true, "task.update": true, "confluence.search": true,
}

// Validate checks workflow structure and references.
func (w *Workflow) Validate(files map[string]string) error {
	if len(w.Steps) == 0 {
		return fmt.Errorf("workflow has no steps")
	}
	ids := map[string]bool{}
	for i, s := range w.Steps {
		if s.ID == "" {
			return fmt.Errorf("step #%d: id required", i+1)
		}
		if ids[s.ID] {
			return fmt.Errorf("duplicate step id %q", s.ID)
		}
		if s.ID == "end" {
			return fmt.Errorf("step id \"end\" is reserved")
		}
		ids[s.ID] = true
		w.Steps[i].Name = strings.TrimSpace(s.Name) // optional display title; blank = absent
		if !KnownStepTypes[s.Type] {
			return fmt.Errorf("step %s: unknown type %q", s.ID, s.Type)
		}
		for _, k := range []string{"prompt_file", "body_file"} {
			if f, ok := s.With[k].(string); ok {
				if _, ok := files[f]; !ok {
					return fmt.Errorf("step %s: %s %q not found in project dir", s.ID, k, f)
				}
			}
		}
	}
	for _, s := range w.Steps {
		for _, target := range []string{s.Next, s.OnFailure, s.OnBlocked, s.OnNoCode} {
			if target != "" && target != "end" && target != "fail" && !ids[target] {
				return fmt.Errorf("step %s: jumps to unknown step %q", s.ID, target)
			}
		}
		if t, ok := s.With["changes_to"].(string); ok && s.Type == "approval" && !strings.Contains(t, "{{") && !ids[t] {
			return fmt.Errorf("step %s: changes_to unknown step %q", s.ID, t)
		}
	}
	return nil
}

// StepIndex returns the index of a step id, or -1.
func (w *Workflow) StepIndex(id string) int {
	for i, s := range w.Steps {
		if s.ID == id {
			return i
		}
	}
	return -1
}

func strictUnmarshal(b []byte, v any) error {
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	return dec.Decode(v)
}
