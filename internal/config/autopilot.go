package config

import (
	_ "embed"
	"fmt"
	"net/url"
	"strings"
	"text/template"
	"time"
)

type AutopilotConfig struct {
	Enabled    bool     `yaml:"enabled" json:"enabled"`
	Repos      []string `yaml:"repos" json:"repos"`
	Commands   []string `yaml:"commands" json:"commands"`
	Focus      []string `yaml:"focus" json:"focus"`
	PromptFile string   `yaml:"prompt_file" json:"prompt_file"`
	Model      string   `yaml:"model" json:"model"`
	Timeout    Duration `yaml:"timeout" json:"timeout"`
	Labels     []string `yaml:"labels" json:"labels"`

	AutopilotLimits `yaml:",inline"`
	DedupeWindow    Duration `yaml:"dedupe_window" json:"dedupe_window"`

	App *AutopilotApp `yaml:"app" json:"app,omitempty"`
}

type AutopilotApp struct {
	Start        string   `yaml:"start" json:"start"`
	Ready        string   `yaml:"ready" json:"ready"`
	ReadyTimeout Duration `yaml:"ready_timeout" json:"ready_timeout"`
	URL          string   `yaml:"url" json:"url"`
	E2E          []string `yaml:"e2e" json:"e2e"`
}

func (a *AutopilotApp) ReadyURL() string {
	ready := strings.TrimSpace(a.Ready)
	if strings.HasPrefix(ready, "http://") || strings.HasPrefix(ready, "https://") {
		return ready
	}
	return ""
}

var defaultAutopilotLabels = []string{"autopilot"}

func applyAutopilotDefaults(a *AutopilotConfig) {
	if a.Labels == nil {
		a.Labels = append([]string(nil), defaultAutopilotLabels...)
	}
	if a.Timeout == 0 {
		a.Timeout = Duration(45 * time.Minute)
	}
	if a.MaxActiveTasks == 0 {
		a.MaxActiveTasks = 3
	}
	if a.MaxTasksPerCycle == 0 {
		a.MaxTasksPerCycle = 3
	}
	if a.MaxTasksPerDay == 0 {
		a.MaxTasksPerDay = 10
	}
	if a.MaxUsagePct == 0 {
		a.MaxUsagePct = 80
	}
	if a.IdleInterval == 0 {
		a.IdleInterval = Duration(6 * time.Hour)
	}
	if a.DedupeWindow == 0 {
		a.DedupeWindow = Duration(30 * 24 * time.Hour)
	}
	if a.App != nil && a.App.ReadyTimeout == 0 {
		a.App.ReadyTimeout = Duration(2 * time.Minute)
	}
}

func (p *Project) validateAutopilot() error {
	a := &p.Autopilot
	if !a.Enabled {
		return nil
	}
	if !p.HasTracker() {
		return fmt.Errorf("autopilot requires a tracker (tasks go through ingest)")
	}
	if err := a.AutopilotLimits.Validate(); err != nil {
		return fmt.Errorf("autopilot: %w", err)
	}
	if a.Timeout < 0 || a.DedupeWindow <= 0 {
		return fmt.Errorf("autopilot: timeout and dedupe_window must be > 0")
	}
	for _, name := range a.Repos {
		if _, ok := p.Repo(name); !ok {
			return fmt.Errorf("autopilot.repos: unknown repo %q", name)
		}
	}
	for _, r := range p.AutopilotRepos() {
		for _, c := range a.Commands {
			if _, ok := r.Commands[c]; !ok {
				return fmt.Errorf("autopilot.commands: repo %s has no command %q (repos[].commands)", r.Name, c)
			}
		}
	}
	if app := a.App; app != nil {
		if app.Start != "" && strings.TrimSpace(app.Ready) == "" {
			return fmt.Errorf("autopilot.app.ready is required when app.start is set")
		}
		if ready := app.ReadyURL(); ready != "" {
			if u, err := url.Parse(ready); err != nil || u.Host == "" {
				return fmt.Errorf("autopilot.app.ready: invalid URL %q", ready)
			}
		}
		if app.ReadyTimeout < 0 {
			return fmt.Errorf("autopilot.app.ready_timeout must be > 0")
		}
	}
	return nil
}

func (p *Project) validateAutopilotPrompt(files map[string]string) error {
	a := &p.Autopilot
	if !a.Enabled || a.PromptFile == "" {
		return nil
	}
	f, ok := files[a.PromptFile]
	if !ok {
		return fmt.Errorf("autopilot.prompt_file %q not found in project dir", a.PromptFile)
	}
	if _, err := RenderAutopilotPrompt(f, AutopilotPrompt{}); err != nil {
		return fmt.Errorf("autopilot.prompt_file %s: %w", a.PromptFile, err)
	}
	return nil
}

//go:embed autopilot_prompt.md
var defaultAutopilotPrompt string

func (b *Bundle) AutopilotPromptTemplate() string {
	if f := b.Project.Autopilot.PromptFile; f != "" {
		return b.Files[f]
	}
	return defaultAutopilotPrompt
}

type AutopilotPrompt struct {
	Project  string
	Repo     RepoConfig
	Commands []CommandOutput
	App      AppStatus
	Recent   []string
	Focus    []string
	Max      int
}

type CommandOutput struct {
	Name     string
	Command  string
	ExitCode int
	OK       bool
	Duration string
	Output   string
}

type AppStatus struct {
	Enabled bool
	URL     string
	Ready   bool
	Error   string
	Log     string
	E2E     []CommandOutput
}

func RenderAutopilotPrompt(text string, data AutopilotPrompt) (string, error) {
	t, err := template.New("autopilot").Funcs(template.FuncMap{
		"join":  strings.Join,
		"lower": strings.ToLower,
		"trim":  strings.TrimSpace,
	}).Option("missingkey=zero").Parse(text)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if err := t.Execute(&b, data); err != nil {
		return "", err
	}
	return b.String(), nil
}

func (p *Project) AutopilotRepos() []RepoConfig {
	if len(p.Autopilot.Repos) == 0 {
		return p.Repos
	}
	var out []RepoConfig
	for _, name := range p.Autopilot.Repos {
		if r, ok := p.Repo(name); ok {
			out = append(out, *r)
		}
	}
	return out
}

func (p *Project) AutopilotCommands(r RepoConfig) []string {
	if len(p.Autopilot.Commands) > 0 {
		return p.Autopilot.Commands
	}
	var out []string
	for _, c := range []string{"test", "lint"} {
		if _, ok := r.Commands[c]; ok {
			out = append(out, c)
		}
	}
	return out
}

func (p *Project) UsesIngest() bool { return p.Ingest.Enabled || p.Autopilot.Enabled }

type AutopilotLimits struct {
	MaxActiveTasks   int      `yaml:"max_active_tasks" json:"max_active_tasks"`
	MaxTasksPerCycle int      `yaml:"max_tasks_per_cycle" json:"max_tasks_per_cycle"`
	MaxTasksPerDay   int      `yaml:"max_tasks_per_day" json:"max_tasks_per_day"`
	MaxUsagePct      float64  `yaml:"max_usage_pct" json:"max_usage_pct"`
	BudgetUSDPerDay  float64  `yaml:"budget_usd_per_day" json:"budget_usd_per_day"`
	IdleInterval     Duration `yaml:"idle_interval" json:"idle_interval"`
}

func (l AutopilotLimits) Validate() error {
	if l.MaxActiveTasks <= 0 || l.MaxTasksPerCycle <= 0 || l.MaxTasksPerDay <= 0 {
		return fmt.Errorf("max_active_tasks, max_tasks_per_cycle and max_tasks_per_day must be > 0")
	}
	if l.MaxUsagePct < 1 || l.MaxUsagePct > 100 {
		return fmt.Errorf("max_usage_pct must be between 1 and 100")
	}
	if l.BudgetUSDPerDay < 0 {
		return fmt.Errorf("budget_usd_per_day must be >= 0")
	}
	if l.IdleInterval <= 0 {
		return fmt.Errorf("idle_interval must be > 0")
	}
	return nil
}

type LimitOverrides struct {
	MaxActiveTasks   *int      `json:"max_active_tasks,omitempty"`
	MaxTasksPerCycle *int      `json:"max_tasks_per_cycle,omitempty"`
	MaxTasksPerDay   *int      `json:"max_tasks_per_day,omitempty"`
	MaxUsagePct      *float64  `json:"max_usage_pct,omitempty"`
	BudgetUSDPerDay  *float64  `json:"budget_usd_per_day,omitempty"`
	IdleInterval     *Duration `json:"idle_interval,omitempty"`
}

const (
	LimitFromYAML     = "yaml"
	LimitFromOverride = "override"
)

func (l AutopilotLimits) Merge(o LimitOverrides) (AutopilotLimits, map[string]string) {
	src := map[string]string{}
	for _, k := range Keys(o) {
		src[k] = LimitFromYAML
	}
	for _, k := range overlay(&l, o) {
		src[k] = LimitFromOverride
	}
	return l, src
}

func (o LimitOverrides) Update(n LimitOverrides) LimitOverrides {
	overlay(&o, n)
	return o
}
