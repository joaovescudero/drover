package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// SettingsFile is the reserved bundle file holding the server-side project
// settings (overrides edited from the dashboard/CLI). The server injects it
// into the bundle files, so the bundle Version changes with the settings and
// workers re-download and apply them exactly like the server. A file with
// this name in the project directory on disk is ignored.
const SettingsFile = "project.settings.json"

// Skill is a Claude Code skill installed for the agent (SKILL.md). With
// Source the entry is external: Name labels the entry (toggle, cache key),
// Description is an optional note, Body is empty, and the skills installed
// are the ones the source produces (one entry may give several).
type Skill struct {
	Name        string       `json:"name"`
	Description string       `json:"description"`
	Body        string       `json:"body"` // markdown instructions after the frontmatter
	Source      *SkillSource `json:"source,omitempty"`
	Disabled    bool         `json:"disabled,omitempty"`
}

// Skill source types.
const (
	SkillSourceCommand = "command"
	SkillSourceGit     = "git"
)

// SkillSource is where an external skill entry comes from: a command run by
// the worker in an empty temp dir (e.g. `npx -y skills add o/r -a
// claude-code -y`), or a public git repository.
type SkillSource struct {
	Type    string   `json:"type"`              // command | git
	Run     string   `json:"run,omitempty"`     // command
	Timeout Duration `json:"timeout,omitempty"` // command (default 5m)
	URL     string   `json:"url,omitempty"`     // git
	Ref     string   `json:"ref,omitempty"`     // git branch or tag (default main)
	Path    string   `json:"path,omitempty"`    // git: dir that is a skill or holds skills
}

// SkillSourceDefaultTimeout bounds a command source without timeout.
const SkillSourceDefaultTimeout = 5 * time.Minute

// Label is a short description of the source for lists.
func (s *SkillSource) Label() string {
	switch s.Type {
	case SkillSourceCommand:
		r := strings.Join(strings.Fields(s.Run), " ")
		if len(r) > 60 {
			r = r[:57] + "…"
		}
		return r
	case SkillSourceGit:
		u := strings.TrimSuffix(strings.TrimSuffix(s.URL, "/"), ".git")
		if i := strings.LastIndexAny(u, "/:"); i >= 0 {
			if j := strings.LastIndexAny(u[:i], "/:"); j >= 0 {
				u = u[j+1:]
			}
		}
		ref := s.Ref
		if ref == "" {
			ref = "main"
		}
		l := "git " + u + "@" + ref
		if s.Path != "" {
			l += ":" + s.Path
		}
		return l
	}
	return s.Type
}

// ProjectSettings are server-side overrides of a project.yaml. A nil field
// keeps the project.yaml value.
type ProjectSettings struct {
	Hosts     *[]string          `json:"hosts,omitempty"` // [] = any worker
	AI        *AISettings        `json:"ai,omitempty"`
	Intake    *IntakeSettings    `json:"intake,omitempty"`
	Ingest    *IngestSettings    `json:"ingest,omitempty"`
	Autopilot *AutopilotSettings `json:"autopilot,omitempty"`
	// ExternalWrites replaces the whole external_writes block.
	ExternalWrites *ExternalWrites `json:"external_writes,omitempty"`
	// Skills are installed for the agent in every run of the project (on
	// top of the host's; same name: the project's wins).
	Skills []Skill `json:"skills,omitempty"`
	// MCPServers are merged over ai.mcp_servers (same name: these win).
	MCPServers map[string]MCPServer `json:"mcp_servers,omitempty"`
	// Version changes on every save (empty: never saved); UpdatedAt is when.
	Version   string    `json:"version,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// AISettings override ai.*.
type AISettings struct {
	Model         *string        `json:"model,omitempty"`
	FallbackModel *string        `json:"fallback_model,omitempty"`
	Timeout       *Duration      `json:"timeout,omitempty"`
	Ping          *PingSettings  `json:"ping,omitempty"`
	Quota         *QuotaSettings `json:"quota,omitempty"`
}

// QuotaSettings override ai.quota.* (0 = no cap, like the yaml).
type QuotaSettings struct {
	Max5hPct        *float64 `json:"max_5h_pct,omitempty"`
	Max7dPct        *float64 `json:"max_7d_pct,omitempty"`
	BudgetUSDPerDay *float64 `json:"budget_usd_per_day,omitempty"`
}

// PingSettings override ai.ping.*.
type PingSettings struct {
	Enabled      *bool     `json:"enabled,omitempty"`
	Times        *[]string `json:"times,omitempty"`
	TZ           *string   `json:"tz,omitempty"`
	SkipIfActive *bool     `json:"skip_if_active,omitempty"`
}

// IntakeSettings override intake.*.
type IntakeSettings struct {
	Enabled       *bool     `json:"enabled,omitempty"`
	Interval      *Duration `json:"interval,omitempty"`
	MaxConcurrent *int      `json:"max_concurrent,omitempty"`
	AutoStart     *bool     `json:"auto_start,omitempty"`
}

// IngestSettings override ingest.*.
type IngestSettings struct {
	Enabled    *bool `json:"enabled,omitempty"`
	StartRun   *bool `json:"start_run,omitempty"`
	ReviewSpec *bool `json:"review_spec,omitempty"`
}

// AutopilotSettings override autopilot.*.
type AutopilotSettings struct {
	Enabled          *bool     `json:"enabled,omitempty"`
	MaxActiveTasks   *int      `json:"max_active_tasks,omitempty"`
	MaxTasksPerCycle *int      `json:"max_tasks_per_cycle,omitempty"`
	MaxTasksPerDay   *int      `json:"max_tasks_per_day,omitempty"`
	MaxUsagePct      *float64  `json:"max_usage_pct,omitempty"`
	BudgetUSDPerDay  *float64  `json:"budget_usd_per_day,omitempty"`
	IdleInterval     *Duration `json:"idle_interval,omitempty"`
}

// Normalize drops empty sub-blocks so equal settings serialize the same.
func (s *ProjectSettings) Normalize() {
	if s.AI != nil && s.AI.Ping != nil && *s.AI.Ping == (PingSettings{}) {
		a := *s.AI // s may be a copy sharing AI: do not change the caller's
		a.Ping = nil
		s.AI = &a
	}
	if s.AI != nil && s.AI.Quota != nil && *s.AI.Quota == (QuotaSettings{}) {
		a := *s.AI
		a.Quota = nil
		s.AI = &a
	}
	if s.AI != nil && *s.AI == (AISettings{}) {
		s.AI = nil
	}
	if s.Intake != nil && *s.Intake == (IntakeSettings{}) {
		s.Intake = nil
	}
	if s.Ingest != nil && *s.Ingest == (IngestSettings{}) {
		s.Ingest = nil
	}
	if s.Autopilot != nil && *s.Autopilot == (AutopilotSettings{}) {
		s.Autopilot = nil
	}
	if len(s.Skills) == 0 {
		s.Skills = nil
	}
	if len(s.MCPServers) == 0 {
		s.MCPServers = nil
	}
}

// Empty reports whether nothing is overridden.
func (s ProjectSettings) Empty() bool {
	s.Normalize()
	return s.Hosts == nil && s.AI == nil && s.Intake == nil && s.Ingest == nil && s.Autopilot == nil &&
		s.ExternalWrites == nil && s.Skills == nil && s.MCPServers == nil
}

// Canonical is the deterministic JSON stored in the bundle (SettingsFile):
// no version or timestamp, so the bundle hash depends only on the values.
// It returns "" for empty settings.
func (s ProjectSettings) Canonical() string {
	s.Normalize()
	s.Version, s.UpdatedAt = "", time.Time{}
	if s.Empty() {
		return ""
	}
	b, _ := json.Marshal(s) // map keys are sorted by encoding/json
	return string(b)
}

// ParseProjectSettings strictly decodes a SettingsFile.
func ParseProjectSettings(raw string) (ProjectSettings, error) {
	var s ProjectSettings
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, fmt.Errorf("%s: %w", SettingsFile, err)
	}
	return s, nil
}

// ApplyProjectSettings overlays s on p (already parsed with defaults).
func ApplyProjectSettings(p *Project, s ProjectSettings) {
	if s.Hosts != nil {
		p.Hosts = slices.Clone(*s.Hosts)
	}
	if a := s.AI; a != nil {
		setIf(&p.AI.Model, a.Model)
		setIf(&p.AI.FallbackModel, a.FallbackModel)
		setIf(&p.AI.Timeout, a.Timeout)
		if o := a.Ping; o != nil {
			c := PingConfig{}
			if p.AI.Ping != nil {
				c = *p.AI.Ping
			}
			setIf(&c.Enabled, o.Enabled)
			setIf(&c.TZ, o.TZ)
			if o.Times != nil {
				c.Times = slices.Clone(*o.Times)
			}
			if o.SkipIfActive != nil {
				v := *o.SkipIfActive
				c.SkipIfActive = &v
			}
			p.AI.Ping = &c
		}
		if o := a.Quota; o != nil {
			c := QuotaConfig{}
			if p.AI.Quota != nil {
				c = *p.AI.Quota
			}
			setIf(&c.Max5hPct, o.Max5hPct)
			setIf(&c.Max7dPct, o.Max7dPct)
			setIf(&c.BudgetUSDPerDay, o.BudgetUSDPerDay)
			p.AI.Quota = &c
		}
	}
	if i := s.Intake; i != nil {
		setIf(&p.Intake.Enabled, i.Enabled)
		setIf(&p.Intake.Interval, i.Interval)
		setIf(&p.Intake.MaxConcurrent, i.MaxConcurrent)
		setIf(&p.Intake.AutoStart, i.AutoStart)
	}
	if i := s.Ingest; i != nil {
		setIf(&p.Ingest.Enabled, i.Enabled)
		setIf(&p.Ingest.StartRun, i.StartRun)
		if i.ReviewSpec != nil {
			v := *i.ReviewSpec
			p.Ingest.ReviewSpec = &v
		}
	}
	if a := s.Autopilot; a != nil {
		setIf(&p.Autopilot.Enabled, a.Enabled)
		setIf(&p.Autopilot.MaxActiveTasks, a.MaxActiveTasks)
		setIf(&p.Autopilot.MaxTasksPerCycle, a.MaxTasksPerCycle)
		setIf(&p.Autopilot.MaxTasksPerDay, a.MaxTasksPerDay)
		setIf(&p.Autopilot.MaxUsagePct, a.MaxUsagePct)
		setIf(&p.Autopilot.BudgetUSDPerDay, a.BudgetUSDPerDay)
		setIf(&p.Autopilot.IdleInterval, a.IdleInterval)
	}
	if s.ExternalWrites != nil {
		p.ExternalWrites = *s.ExternalWrites
	}
	if len(s.MCPServers) > 0 {
		m := maps.Clone(p.AI.MCPServers)
		if m == nil {
			m = map[string]MCPServer{}
		}
		maps.Copy(m, s.MCPServers)
		p.AI.MCPServers = m
	}
	p.Skills = nil
	for _, sk := range s.Skills {
		if !sk.Disabled {
			p.Skills = append(p.Skills, sk)
		}
	}
}

func setIf[T any](dst *T, v *T) {
	if v != nil {
		*dst = *v
	}
}
