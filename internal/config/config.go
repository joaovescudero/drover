package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	_ "time/tzdata"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/quota"
	"github.com/joaovescudero/drover/internal/textutil"

	"gopkg.in/yaml.v3"
)

type Project struct {
	ID             string            `yaml:"id" json:"id"`
	Name           string            `yaml:"name" json:"name"`
	Tracker        TrackerConfig     `yaml:"tracker" json:"tracker"`
	Repos          []RepoConfig      `yaml:"repos" json:"repos"`
	AI             AIConfig          `yaml:"ai" json:"ai"`
	Hosts          []string          `yaml:"hosts" json:"hosts"`
	Workflow       string            `yaml:"workflow" json:"workflow"`
	Intake         IntakeConfig      `yaml:"intake" json:"intake"`
	Git            GitConfig         `yaml:"git" json:"git"`
	Env            map[string]string `yaml:"env" json:"env"`
	SecretEnv      []string          `yaml:"secret_env" json:"secret_env"`
	Isolation      IsolationConfig   `yaml:"isolation" json:"isolation"`
	Ingest         IngestConfig      `yaml:"ingest" json:"ingest"`
	Knowledge      KnowledgeConfig   `yaml:"knowledge" json:"knowledge"`
	Autopilot      AutopilotConfig   `yaml:"autopilot" json:"autopilot"`
	ExternalWrites ExternalWrites    `yaml:"external_writes" json:"external_writes"`
	Health         []HealthCheck     `yaml:"health" json:"health,omitempty"`
	HostSetup      []HostSetup       `yaml:"host_setup" json:"host_setup,omitempty"`
	Queues         QueuesConfig      `yaml:"queues" json:"queues"`
	Skills         []Skill           `yaml:"-" json:"skills,omitempty"`
}

type QueuesConfig struct {
	HoldLabels []string `yaml:"hold_labels" json:"hold_labels,omitempty"`
}

type HealthCheck struct {
	Name    string   `yaml:"name" json:"name"`
	Check   string   `yaml:"check" json:"check"`
	Repair  string   `yaml:"repair" json:"repair,omitempty"`
	Steps   []string `yaml:"steps" json:"steps"`
	Wait    Duration `yaml:"wait" json:"wait,omitempty"`
	Timeout Duration `yaml:"timeout" json:"timeout,omitempty"`
	OS      []string `yaml:"os" json:"os,omitempty"`
	Hosts   []string `yaml:"hosts" json:"hosts,omitempty"`
}

type HostSetup struct {
	Name    string   `yaml:"name" json:"name"`
	Check   string   `yaml:"check" json:"check,omitempty"`
	Run     string   `yaml:"run" json:"run"`
	Timeout Duration `yaml:"timeout" json:"timeout,omitempty"`
	OS      []string `yaml:"os" json:"os,omitempty"`
	Hosts   []string `yaml:"hosts" json:"hosts,omitempty"`
}

func (h HostSetup) AppliesTo(worker, goos string) bool {
	return appliesTo(h.OS, h.Hosts, worker, goos)
}

func appliesTo(oses, hosts []string, worker, goos string) bool {
	return (len(oses) == 0 || slices.Contains(oses, goos)) && hostAllowed(hosts, worker)
}

const AnyHost = "*"

func hostAllowed(hosts []string, worker string) bool {
	return len(hosts) == 0 || slices.Contains(hosts, worker) || slices.Contains(hosts, AnyHost)
}

func CheckHosts(hosts []string, known func(worker string) bool) error {
	for _, h := range hosts {
		if h != AnyHost && !known(h) {
			return fmt.Errorf("unknown host %q", h)
		}
	}
	return nil
}

func validateHostEntry(field string, i int, name string, oses []string, seen map[string]bool) error {
	if name == "" || seen[name] {
		return fmt.Errorf("%s[%d]: name is required and must be unique", field, i)
	}
	seen[name] = true
	for _, o := range oses {
		if !slices.Contains(knownGOOS, o) {
			return fmt.Errorf("%s %s: unknown os %q (GOOS: %s)", field, name, o, strings.Join(knownGOOS, ", "))
		}
	}
	return nil
}

var knownGOOS = []string{"aix", "android", "darwin", "dragonfly", "freebsd", "illumos", "ios", "js",
	"linux", "netbsd", "openbsd", "plan9", "solaris", "wasip1", "windows"}

func (h HealthCheck) AppliesTo(worker, goos string) bool {
	return appliesTo(h.OS, h.Hosts, worker, goos)
}

const (
	WriteTaskCreate   = "task_create"
	WriteTaskComments = "task_comments"
	WriteTaskFields   = "task_fields"
	WriteTaskLabels   = "task_labels"
	WriteTaskStatus   = "task_status"
	WritePRComments   = "pr_comments"
)

const (
	writeModeAll      = "all"
	WriteModeInternal = "internal"
)

type ExternalWrites struct {
	Mode         string `yaml:"mode" json:"mode"`
	TaskCreate   *bool  `yaml:"task_create" json:"task_create,omitempty"`
	TaskComments *bool  `yaml:"task_comments" json:"task_comments,omitempty"`
	TaskFields   *bool  `yaml:"task_fields" json:"task_fields,omitempty"`
	TaskLabels   *bool  `yaml:"task_labels" json:"task_labels,omitempty"`
	TaskStatus   *bool  `yaml:"task_status" json:"task_status,omitempty"`
	PRComments   *bool  `yaml:"pr_comments" json:"pr_comments,omitempty"`
}

var writeKinds = Keys(ExternalWrites{})

func (w ExternalWrites) Allow(kind string) bool {
	if f, ok := fieldByJSON(reflect.ValueOf(w), kind); ok && f.Kind() == reflect.Pointer && !f.IsNil() {
		return f.Elem().Bool()
	}
	return w.Mode != WriteModeInternal
}

type Recorder func(kind, what, content string)

func (w ExternalWrites) Permit(kind, what, content string, rec Recorder) bool {
	if w.Allow(kind) {
		return true
	}
	if rec != nil {
		rec(kind, what, content)
	}
	return false
}

func (w ExternalWrites) Summary() map[string]bool {
	m := map[string]bool{}
	for _, k := range writeKinds {
		m[k] = w.Allow(k)
	}
	return m
}

const (
	TrackerNone         = "none"
	TrackerJira         = "jira"
	TrackerGitHubIssues = "github_issues"
)

const (
	RepoGitHub    = "github"
	RepoBitbucket = "bitbucket"
)

const (
	ProviderClaudeCode = "claude-code"
	ProviderCommand    = "command"
)

const (
	StepEnd  = "end"
	StepFail = "fail"
)

const TransitionClosed = "closed"

type TrackerConfig struct {
	Type        string            `yaml:"type" json:"type"`
	BaseURL     string            `yaml:"base_url" json:"base_url"`
	Email       string            `yaml:"email" json:"email"`
	Token       string            `yaml:"token" json:"token"`
	Query       string            `yaml:"query" json:"query"`
	Owner       string            `yaml:"owner" json:"owner"`
	Repo        string            `yaml:"repo" json:"repo"`
	APIURL      string            `yaml:"api_url" json:"api_url"`
	Transitions map[string]string `yaml:"transitions" json:"transitions"`
	Create      CreateConfig      `yaml:"create" json:"create"`
}

func (t TrackerConfig) CloseTransition() string {
	return strings.TrimSpace(t.Transitions[TransitionClosed])
}

type CreateConfig struct {
	ProjectKey string   `yaml:"project_key" json:"project_key"`
	IssueType  string   `yaml:"issue_type" json:"issue_type"`
	Labels     []string `yaml:"labels" json:"labels"`
	Assignee   string   `yaml:"assignee" json:"assignee"`
}

type IngestConfig struct {
	Enabled    bool   `yaml:"enabled" json:"enabled"`
	StartRun   bool   `yaml:"start_run" json:"start_run"`
	ReviewSpec *bool  `yaml:"review_spec" json:"review_spec,omitempty"`
	RefineStep string `yaml:"refine_step" json:"refine_step"`
}

func (c IngestConfig) ReviewSpecEnabled() bool { return c.ReviewSpec == nil || *c.ReviewSpec }

type KnowledgeConfig struct {
	Confluence *ConfluenceConfig `yaml:"confluence" json:"confluence"`
}

type ConfluenceConfig struct {
	BaseURL string   `yaml:"base_url" json:"base_url"`
	Email   string   `yaml:"email" json:"email"`
	Token   string   `yaml:"token" json:"token"`
	Spaces  []string `yaml:"spaces" json:"spaces"`
}

type RepoConfig struct {
	Name         string            `yaml:"name" json:"name"`
	Type         string            `yaml:"type" json:"type"`
	Owner        string            `yaml:"owner" json:"owner"`
	Repo         string            `yaml:"repo" json:"repo"`
	BaseBranch   string            `yaml:"base_branch" json:"base_branch"`
	BaseBranches []string          `yaml:"base_branches" json:"base_branches,omitempty"`
	APIURL       string            `yaml:"api_url" json:"api_url"`
	Token        string            `yaml:"token" json:"token"`
	Username     string            `yaml:"username" json:"username"`
	GitUser      string            `yaml:"git_user" json:"git_user"`
	Match        MatchConfig       `yaml:"match" json:"match"`
	Setup        []string          `yaml:"setup" json:"setup"`
	Workflow     string            `yaml:"workflow" json:"workflow"`
	Subdir       string            `yaml:"subdir" json:"subdir"`
	Commands     map[string]string `yaml:"commands" json:"commands"`
}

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

type MatchConfig struct {
	Default    bool     `yaml:"default" json:"default"`
	Labels     []string `yaml:"labels" json:"labels"`
	Components []string `yaml:"components" json:"components"`
	TitleRegex string   `yaml:"title_regex" json:"title_regex"`
}

type MCPServer struct {
	Type    string            `yaml:"type" json:"type,omitempty"`
	Command string            `yaml:"command" json:"command,omitempty"`
	Args    []string          `yaml:"args" json:"args,omitempty"`
	Env     map[string]string `yaml:"env" json:"env,omitempty"`
	URL     string            `yaml:"url" json:"url,omitempty"`
	Headers map[string]string `yaml:"headers" json:"headers,omitempty"`
}

var mcpNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func validateMCPServers(field string, servers map[string]MCPServer) error {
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

type AIConfig struct {
	Provider        string               `yaml:"provider" json:"provider"`
	Binary          string               `yaml:"binary" json:"binary"`
	Model           string               `yaml:"model" json:"model"`
	FallbackModel   string               `yaml:"fallback_model" json:"fallback_model"`
	ConfigDir       string               `yaml:"config_dir" json:"config_dir"`
	OAuthToken      string               `yaml:"oauth_token" json:"oauth_token"`
	APIKey          string               `yaml:"api_key" json:"api_key"`
	PermissionMode  string               `yaml:"permission_mode" json:"permission_mode"`
	AllowedTools    []string             `yaml:"allowed_tools" json:"allowed_tools"`
	DisallowedTools []string             `yaml:"disallowed_tools" json:"disallowed_tools"`
	SystemPrompt    string               `yaml:"system_prompt" json:"system_prompt"`
	ExtraArgs       []string             `yaml:"extra_args" json:"extra_args"`
	Command         []string             `yaml:"command" json:"command"`
	Env             map[string]string    `yaml:"env" json:"env"`
	Timeout         Duration             `yaml:"timeout" json:"timeout"`
	MCPServers      map[string]MCPServer `yaml:"mcp_servers" json:"mcp_servers,omitempty"`
	Subscription    *Subscription        `yaml:"subscription" json:"subscription,omitempty"`
	Ping            *PingConfig          `yaml:"ping" json:"ping,omitempty"`
	Quota           quota.Caps           `yaml:"quota" json:"quota,omitzero"`
}

func (p *Project) SubscriptionID() string {
	if s := p.AI.Subscription; s != nil && s.ID != "" {
		return s.ID
	}
	return p.ID
}

type PingConfig struct {
	Enabled      bool     `yaml:"enabled" json:"enabled"`
	Times        []string `yaml:"times" json:"times"`
	TZ           string   `yaml:"tz" json:"tz"`
	SkipIfActive *bool    `yaml:"skip_if_active" json:"skip_if_active,omitempty"`
}

func (c *PingConfig) SkipActive() bool { return c == nil || c.SkipIfActive == nil || *c.SkipIfActive }

const defaultPingTZ = "UTC"

func (c *PingConfig) Zone() string {
	if c == nil || c.TZ == "" {
		return defaultPingTZ
	}
	return c.TZ
}

func (c *PingConfig) Location() (*time.Location, error) { return time.LoadLocation(c.Zone()) }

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

func (p *Project) CanPing() bool { return p.AI.Provider == ProviderClaudeCode && p.AI.APIKey == "" }

func (p *Project) RouteRepo(t model.Task) string {
	var def string
	for _, r := range p.Repos {
		m := r.Match
		if m.Default && def == "" {
			def = r.Name
		}
		if textutil.AnyEqualFold(m.Labels, t.Labels) || textutil.AnyEqualFold(m.Components, t.Components) {
			return r.Name
		}
		if m.TitleRegex != "" {
			if ok, _ := regexp.MatchString(m.TitleRegex, t.Title); ok {
				return r.Name
			}
		}
	}
	return def
}

func (p *Project) HasTracker() bool { return p.Tracker.Type != TrackerNone }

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
		if _, err := time.LoadLocation(c.TZ); err != nil || c.TZ == "Local" {
			return fmt.Errorf("ai.ping.tz: unknown time zone %q (want an IANA name, e.g. America/Sao_Paulo)", c.TZ)
		}
	}
	if c.Enabled {
		if !p.CanPing() {
			return fmt.Errorf("ai.ping.enabled requires a subscription login (ai.provider: claude-code, remove ai.api_key)")
		}
		if len(c.Times) == 0 {
			return fmt.Errorf("ai.ping.times: at least one time is required when enabled")
		}
	}
	return nil
}

type Subscription struct {
	ID         string  `yaml:"id" json:"id"`
	MonthlyUSD float64 `yaml:"monthly_usd" json:"monthly_usd"`
}

type IntakeConfig struct {
	Enabled       bool     `yaml:"enabled" json:"enabled"`
	Interval      Duration `yaml:"interval" json:"interval"`
	MaxConcurrent int      `yaml:"max_concurrent" json:"max_concurrent"`
	AutoStart     bool     `yaml:"auto_start" json:"auto_start"`
}

type GitConfig struct {
	AuthorName  string `yaml:"author_name" json:"author_name"`
	AuthorEmail string `yaml:"author_email" json:"author_email"`
	SigningKey  string `yaml:"signing_key" json:"signing_key"`
}

type IsolationConfig struct {
	Home    string   `yaml:"home" json:"home"`
	PassEnv []string `yaml:"pass_env" json:"pass_env"`
}

const (
	HomeReal    = "real"
	HomeProject = "project"
)

type Workflow struct {
	Name  string         `yaml:"name" json:"name"`
	Vars  map[string]any `yaml:"vars" json:"vars"`
	Steps []Step         `yaml:"steps" json:"steps"`
}

type Step struct {
	ID              string         `yaml:"id" json:"id"`
	Name            string         `yaml:"name" json:"name"`
	Type            string         `yaml:"type" json:"type"`
	When            string         `yaml:"when" json:"when"`
	With            map[string]any `yaml:"with" json:"with"`
	Next            string         `yaml:"next" json:"next"`
	OnFailure       string         `yaml:"on_failure" json:"on_failure"`
	OnBlocked       string         `yaml:"on_blocked" json:"on_blocked"`
	OnNoCode        string         `yaml:"on_no_code" json:"on_no_code"`
	MaxVisits       int            `yaml:"max_visits" json:"max_visits"`
	ContinueOnError bool           `yaml:"continue_on_error" json:"continue_on_error"`
	Timeout         Duration       `yaml:"timeout" json:"timeout"`
	Retries         int            `yaml:"retries" json:"retries"`
}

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

type Bundle struct {
	Project   Project              `json:"project"`
	Workflows map[string]*Workflow `json:"workflows"`
	Files     map[string]string    `json:"files"`
	Version   string               `json:"version"`
}

var idRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,40}$`)

func ValidID(id string) bool { return idRe.MatchString(id) }

var warnedSettingsFile atomic.Bool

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
			return nil
		}
		if p == SettingsFile {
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
		ps, err := parseProjectSettings(raw)
		if err != nil {
			return nil, err
		}
		ps.applyTo(p)
		if ps.Autopilot != nil {
			if err := p.Autopilot.AutopilotLimits.Validate(); err != nil {
				return nil, fmt.Errorf("autopilot: %w", err)
			}
		}
	}
	if err := p.validate(); err != nil {
		return nil, err
	}
	if err := p.validateAutopilotPrompt(files); err != nil {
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
		if p.Ingest.Enabled && p.Ingest.ReviewSpecEnabled() && wf.StepIndex(p.Ingest.RefineStep) < 0 {
			return nil, fmt.Errorf("%s: ingest.refine_step %q not found (set ingest.refine_step or ingest.review_spec: false)", ref, p.Ingest.RefineStep)
		}
	}
	b.Version = hashFiles(files)
	return b, nil
}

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

func (b *Bundle) WorkflowFor(repo string) *Workflow {
	for _, r := range b.Project.Repos {
		if r.Name == repo && r.Workflow != "" {
			return b.Workflows[r.Workflow]
		}
	}
	return b.Workflows[b.Project.Workflow]
}

func (p *Project) Repo(name string) (*RepoConfig, bool) {
	for i := range p.Repos {
		if p.Repos[i].Name == name {
			return &p.Repos[i], true
		}
	}
	return nil, false
}

func (p *Project) AllowsHost(worker string) bool { return hostAllowed(p.Hosts, worker) }

func applyProjectDefaults(p *Project) {
	if p.Name == "" {
		p.Name = p.ID
	}
	if p.Workflow == "" {
		p.Workflow = "workflow.yaml"
	}
	if p.AI.Provider == "" {
		p.AI.Provider = ProviderClaudeCode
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
		p.Isolation.Home = "project"
	}
	if p.Tracker.Type == "" {
		p.Tracker.Type = TrackerNone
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

func (p *Project) validate() error {
	if !idRe.MatchString(p.ID) {
		return fmt.Errorf("project id %q invalid (lowercase letters, digits, - _)", p.ID)
	}
	switch p.Tracker.Type {
	case TrackerJira:
		if p.Tracker.BaseURL == "" || p.Tracker.Token == "" || p.Tracker.Email == "" {
			return fmt.Errorf("tracker jira requires base_url, email and token")
		}
	case TrackerGitHubIssues:
		if p.Tracker.Owner == "" || p.Tracker.Repo == "" || p.Tracker.Token == "" {
			return fmt.Errorf("tracker github_issues requires owner, repo and token")
		}
	case TrackerNone:
		if p.Ingest.Enabled {
			return fmt.Errorf("ingest requires a tracker")
		}
	default:
		return fmt.Errorf("unknown tracker type %q", p.Tracker.Type)
	}
	if p.UsesIngest() && p.Tracker.Type == TrackerJira && p.Tracker.Create.ProjectKey == "" {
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
		if r.Type != RepoGitHub && r.Type != RepoBitbucket {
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
	case ProviderClaudeCode:
	case ProviderCommand:
		if len(p.AI.Command) == 0 {
			return fmt.Errorf("ai provider command requires ai.command")
		}
	default:
		return fmt.Errorf("unknown ai provider %q", p.AI.Provider)
	}
	if sub := p.AI.Subscription; sub != nil && (sub.MonthlyUSD < 0 || sub.MonthlyUSD > 100000) {
		return fmt.Errorf("ai.subscription.monthly_usd must be between 0 and 100000")
	}
	if err := validateMCPServers("ai.mcp_servers", p.AI.MCPServers); err != nil {
		return err
	}
	if err := p.validatePing(); err != nil {
		return err
	}
	if err := p.AI.Quota.Validate(); err != nil {
		return fmt.Errorf("ai.quota.%w", err)
	}
	if p.AI.Timeout < 0 {
		return fmt.Errorf("ai.timeout must be >= 0 (0 = default)")
	}
	if i := p.Intake; i.MaxConcurrent < 1 || i.MaxConcurrent > 50 {
		return fmt.Errorf("intake.max_concurrent must be between 1 and 50")
	} else if i.Interval.D() < 30*time.Second {
		return fmt.Errorf("intake.interval must be >= 30s")
	}
	healthSeen := map[string]bool{}
	for i, h := range p.Health {
		if err := validateHostEntry("health", i, h.Name, h.OS, healthSeen); err != nil {
			return err
		}
		if strings.TrimSpace(h.Check) == "" || len(h.Steps) == 0 {
			return fmt.Errorf("health %s: check and steps are required", h.Name)
		}
	}
	setupSeen := map[string]bool{}
	for i, h := range p.HostSetup {
		if err := validateHostEntry("host_setup", i, h.Name, h.OS, setupSeen); err != nil {
			return err
		}
		if strings.TrimSpace(h.Run) == "" {
			return fmt.Errorf("host_setup %s: run is required", h.Name)
		}
	}
	switch p.ExternalWrites.Mode {
	case "", writeModeAll, WriteModeInternal:
	default:
		return fmt.Errorf("external_writes.mode must be all or internal")
	}
	switch p.Isolation.Home {
	case HomeReal, HomeProject:
	default:
		return fmt.Errorf("isolation.home must be %s or %s", HomeReal, HomeProject)
	}
	return p.validateAutopilot()
}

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
		if s.ID == StepEnd || s.ID == StepFail {
			return fmt.Errorf("step id %q is reserved", s.ID)
		}
		ids[s.ID] = true
		w.Steps[i].Name = strings.TrimSpace(s.Name)
		if !KnownStepTypes[s.Type] {
			return fmt.Errorf("step %s: unknown type %q", s.ID, s.Type)
		}
		for _, k := range BundleFileKeys {
			if f, ok := s.With[k].(string); ok {
				if _, ok := files[f]; !ok {
					return fmt.Errorf("step %s: %s %q not found in project dir", s.ID, k, f)
				}
			}
		}
	}
	for _, s := range w.Steps {
		for _, target := range []string{s.Next, s.OnFailure, s.OnBlocked, s.OnNoCode} {
			if target != "" && target != StepEnd && target != StepFail && !ids[target] {
				return fmt.Errorf("step %s: jumps to unknown step %q", s.ID, target)
			}
		}
		if k := withJumps[s.Type]; k != "" {
			if t, ok := s.With[k].(string); ok && t != "" && !strings.Contains(t, "{{") && !ids[t] {
				return fmt.Errorf("step %s: %s unknown step %q", s.ID, k, t)
			}
		}
	}
	return nil
}

var withJumps = map[string]string{
	StepTypeApproval:      WithChangesTo,
	StepTypeVCSWaitChecks: WithOnConflict,
	StepTypeVCSMerge:      WithOnChecks,
}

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

func IsUnknownFieldErr(err error) bool {
	if err == nil {
		return false
	}
	if strings.Contains(err.Error(), "json: unknown field ") {
		return true
	}
	var te *yaml.TypeError
	if !errors.As(err, &te) {
		return false
	}
	for _, e := range te.Errors {
		if strings.Contains(e, "not found in type") {
			return true
		}
	}
	return false
}
