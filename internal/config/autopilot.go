package config

import (
	"fmt"
	"strconv"
	"strings"
	"text/template"
	"time"
)

// AutopilotConfig turns on a continuous loop that tests the repository,
// asks an agent for improvements and feeds them into the ingest pipeline.
//
//	autopilot:
//	  enabled: true
//	  commands: [test, lint]
//	  max_active_tasks: 3
//	  max_usage_pct: 80
type AutopilotConfig struct {
	Enabled    bool     `yaml:"enabled" json:"enabled"`
	Repos      []string `yaml:"repos" json:"repos"`       // default: all
	Commands   []string `yaml:"commands" json:"commands"` // names in repo.commands; default test+lint (when present)
	Focus      []string `yaml:"focus" json:"focus"`
	PromptFile string   `yaml:"prompt_file" json:"prompt_file"` // default: built-in prompt
	Model      string   `yaml:"model" json:"model"`
	Timeout    Duration `yaml:"timeout" json:"timeout"` // agent timeout per repo analysis
	Labels     []string `yaml:"labels" json:"labels"`   // added to created tasks (besides tracker.create.labels)

	MaxActiveTasks   int      `yaml:"max_active_tasks" json:"max_active_tasks"`
	MaxTasksPerCycle int      `yaml:"max_tasks_per_cycle" json:"max_tasks_per_cycle"`
	MaxTasksPerDay   int      `yaml:"max_tasks_per_day" json:"max_tasks_per_day"`
	MaxUsagePct      float64  `yaml:"max_usage_pct" json:"max_usage_pct"`           // % of the subscription window (5h/7d)
	BudgetUSDPerDay  float64  `yaml:"budget_usd_per_day" json:"budget_usd_per_day"` // fallback when no %; 0 = off
	IdleInterval     Duration `yaml:"idle_interval" json:"idle_interval"`           // wait after an empty or failed cycle
	DedupeWindow     Duration `yaml:"dedupe_window" json:"dedupe_window"`

	App *AutopilotApp `yaml:"app" json:"app,omitempty"`
}

// AutopilotApp starts the application so e2e commands and the agent can
// exercise it.
type AutopilotApp struct {
	Start        string   `yaml:"start" json:"start"`                 // run in background (own process group)
	Ready        string   `yaml:"ready" json:"ready"`                 // URL (2xx) or command (exit 0)
	ReadyTimeout Duration `yaml:"ready_timeout" json:"ready_timeout"` // default 2m
	URL          string   `yaml:"url" json:"url"`                     // given to the agent as {{.App.URL}}
	E2E          []string `yaml:"e2e" json:"e2e"`                     // commands run once ready
}

// DefaultAutopilotLabels are used when autopilot.labels is not set.
var DefaultAutopilotLabels = []string{"autopilot"}

func applyAutopilotDefaults(a *AutopilotConfig) {
	if a.Labels == nil {
		a.Labels = append([]string(nil), DefaultAutopilotLabels...)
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

// validateAutopilot checks the block. files is the project dir (nil skips
// the prompt_file check).
func (p *Project) validateAutopilot(files map[string]string) error {
	a := &p.Autopilot
	if !a.Enabled {
		return nil
	}
	if p.Tracker.Type == "none" {
		return fmt.Errorf("autopilot requires a tracker (tasks go through ingest)")
	}
	if err := a.Limits().Validate(); err != nil {
		return fmt.Errorf("autopilot: %w", err)
	}
	if a.Timeout < 0 || a.DedupeWindow <= 0 {
		return fmt.Errorf("autopilot: timeout and dedupe_window must be > 0")
	}
	if a.PromptFile != "" && files != nil {
		f, ok := files[a.PromptFile]
		if !ok {
			return fmt.Errorf("autopilot.prompt_file %q not found in project dir", a.PromptFile)
		}
		if _, err := ParseAutopilotPrompt(f); err != nil {
			return fmt.Errorf("autopilot.prompt_file %s: %w", a.PromptFile, err)
		}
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
		if app.ReadyTimeout < 0 {
			return fmt.Errorf("autopilot.app.ready_timeout must be > 0")
		}
	}
	return nil
}

// ParseAutopilotPrompt parses an autopilot prompt template with the
// functions available to it.
func ParseAutopilotPrompt(text string) (*template.Template, error) {
	return template.New("autopilot").Funcs(template.FuncMap{
		"join":  strings.Join,
		"lower": strings.ToLower,
		"trim":  strings.TrimSpace,
	}).Option("missingkey=zero").Parse(text)
}

// AutopilotRepos returns the repos the autopilot analyzes.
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

// AutopilotCommands returns the command names to run for a repo: the
// configured list, or test+lint when present.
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

// UsesIngest reports whether the project's ingest pipeline must run (inbox
// briefings or autopilot findings).
func (p *Project) UsesIngest() bool { return p.Ingest.Enabled || p.Autopilot.Enabled }

// ---------------------------------------------------------------- limits

// AutopilotLimits are the limits editable from the dashboard/CLI.
type AutopilotLimits struct {
	MaxActiveTasks   int      `json:"max_active_tasks"`
	MaxTasksPerCycle int      `json:"max_tasks_per_cycle"`
	MaxTasksPerDay   int      `json:"max_tasks_per_day"`
	MaxUsagePct      float64  `json:"max_usage_pct"`
	BudgetUSDPerDay  float64  `json:"budget_usd_per_day"`
	IdleInterval     Duration `json:"idle_interval"`
}

// LimitKeys lists the editable keys, in display order.
var LimitKeys = []string{"max_active_tasks", "max_tasks_per_cycle", "max_tasks_per_day", "max_usage_pct", "budget_usd_per_day", "idle_interval"}

// Limits returns the limits configured in YAML.
func (a AutopilotConfig) Limits() AutopilotLimits {
	return AutopilotLimits{a.MaxActiveTasks, a.MaxTasksPerCycle, a.MaxTasksPerDay, a.MaxUsagePct, a.BudgetUSDPerDay, a.IdleInterval}
}

// Validate checks the limits.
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

// LimitOverrides are values set from the dashboard/CLI; nil = use YAML.
type LimitOverrides struct {
	MaxActiveTasks   *int      `json:"max_active_tasks,omitempty"`
	MaxTasksPerCycle *int      `json:"max_tasks_per_cycle,omitempty"`
	MaxTasksPerDay   *int      `json:"max_tasks_per_day,omitempty"`
	MaxUsagePct      *float64  `json:"max_usage_pct,omitempty"`
	BudgetUSDPerDay  *float64  `json:"budget_usd_per_day,omitempty"`
	IdleInterval     *Duration `json:"idle_interval,omitempty"`
}

// Merge overlays o on top of the YAML limits. It returns the effective
// limits and key -> "yaml" | "override".
func (l AutopilotLimits) Merge(o LimitOverrides) (AutopilotLimits, map[string]string) {
	src := map[string]string{}
	for _, k := range LimitKeys {
		src[k] = "yaml"
	}
	if o.MaxActiveTasks != nil {
		l.MaxActiveTasks, src["max_active_tasks"] = *o.MaxActiveTasks, "override"
	}
	if o.MaxTasksPerCycle != nil {
		l.MaxTasksPerCycle, src["max_tasks_per_cycle"] = *o.MaxTasksPerCycle, "override"
	}
	if o.MaxTasksPerDay != nil {
		l.MaxTasksPerDay, src["max_tasks_per_day"] = *o.MaxTasksPerDay, "override"
	}
	if o.MaxUsagePct != nil {
		l.MaxUsagePct, src["max_usage_pct"] = *o.MaxUsagePct, "override"
	}
	if o.BudgetUSDPerDay != nil {
		l.BudgetUSDPerDay, src["budget_usd_per_day"] = *o.BudgetUSDPerDay, "override"
	}
	if o.IdleInterval != nil {
		l.IdleInterval, src["idle_interval"] = *o.IdleInterval, "override"
	}
	return l, src
}

// Update overlays the non-nil fields of n onto o.
func (o LimitOverrides) Update(n LimitOverrides) LimitOverrides {
	if n.MaxActiveTasks != nil {
		o.MaxActiveTasks = n.MaxActiveTasks
	}
	if n.MaxTasksPerCycle != nil {
		o.MaxTasksPerCycle = n.MaxTasksPerCycle
	}
	if n.MaxTasksPerDay != nil {
		o.MaxTasksPerDay = n.MaxTasksPerDay
	}
	if n.MaxUsagePct != nil {
		o.MaxUsagePct = n.MaxUsagePct
	}
	if n.BudgetUSDPerDay != nil {
		o.BudgetUSDPerDay = n.BudgetUSDPerDay
	}
	if n.IdleInterval != nil {
		o.IdleInterval = n.IdleInterval
	}
	return o
}

// Set parses one key/value (CLI --set key=value) into o. o is unchanged on error.
func (o *LimitOverrides) Set(key, value string) error {
	value = strings.TrimSpace(value)
	bad := fmt.Errorf("%s: invalid value %q", key, value)
	n, ierr := strconv.Atoi(value)
	f, ferr := strconv.ParseFloat(strings.TrimSuffix(value, "%"), 64)
	switch key {
	case "max_active_tasks", "max_tasks_per_cycle", "max_tasks_per_day":
		if ierr != nil {
			return bad
		}
		switch key {
		case "max_active_tasks":
			o.MaxActiveTasks = &n
		case "max_tasks_per_cycle":
			o.MaxTasksPerCycle = &n
		default:
			o.MaxTasksPerDay = &n
		}
	case "max_usage_pct", "budget_usd_per_day":
		if ferr != nil {
			return bad
		}
		if key == "max_usage_pct" {
			o.MaxUsagePct = &f
		} else {
			o.BudgetUSDPerDay = &f
		}
	case "idle_interval":
		d, err := time.ParseDuration(value)
		if err != nil {
			return bad
		}
		dd := Duration(d)
		o.IdleInterval = &dd
	default:
		return fmt.Errorf("unknown limit %q (one of %s)", key, strings.Join(LimitKeys, ", "))
	}
	return nil
}
