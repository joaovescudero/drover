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

const SettingsFile = "project.settings.json"

type Skill struct {
	Name        string       `json:"name"`
	Description string       `json:"description"`
	Body        string       `json:"body"`
	Source      *SkillSource `json:"source,omitempty"`
	Disabled    bool         `json:"disabled,omitempty"`
}

const (
	SkillSourceCommand = "command"
	SkillSourceGit     = "git"
)

type SkillSource struct {
	Type    string   `json:"type"`
	Run     string   `json:"run,omitempty"`
	Timeout Duration `json:"timeout,omitempty"`
	URL     string   `json:"url,omitempty"`
	Ref     string   `json:"ref,omitempty"`
	Path    string   `json:"path,omitempty"`
}

const SkillSourceDefaultTimeout = 5 * time.Minute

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

type ProjectSettings struct {
	Hosts          *[]string            `json:"hosts,omitempty"`
	AI             *AISettings          `json:"ai,omitempty"`
	Intake         *IntakeSettings      `json:"intake,omitempty"`
	Ingest         *IngestSettings      `json:"ingest,omitempty"`
	Autopilot      *AutopilotSettings   `json:"autopilot,omitempty"`
	ExternalWrites *ExternalWrites      `json:"external_writes,omitempty"`
	Skills         []Skill              `json:"skills,omitempty"`
	MCPServers     map[string]MCPServer `json:"mcp_servers,omitempty"`
	Version        string               `json:"version,omitempty"`
	UpdatedAt      time.Time            `json:"updated_at,omitempty"`
}

type AISettings struct {
	Model         *string        `json:"model,omitempty"`
	FallbackModel *string        `json:"fallback_model,omitempty"`
	Timeout       *Duration      `json:"timeout,omitempty"`
	Ping          *PingSettings  `json:"ping,omitempty"`
	Quota         *QuotaSettings `json:"quota,omitempty"`
}

type QuotaSettings struct {
	Max5hPct        *float64 `json:"max_5h_pct,omitempty"`
	Max7dPct        *float64 `json:"max_7d_pct,omitempty"`
	BudgetUSDPerDay *float64 `json:"budget_usd_per_day,omitempty"`
}

type PingSettings struct {
	Enabled      *bool     `json:"enabled,omitempty"`
	Times        *[]string `json:"times,omitempty"`
	TZ           *string   `json:"tz,omitempty"`
	SkipIfActive *bool     `json:"skip_if_active,omitempty"`
}

type IntakeSettings struct {
	Enabled       *bool     `json:"enabled,omitempty"`
	Interval      *Duration `json:"interval,omitempty"`
	MaxConcurrent *int      `json:"max_concurrent,omitempty"`
	AutoStart     *bool     `json:"auto_start,omitempty"`
}

type IngestSettings struct {
	Enabled    *bool `json:"enabled,omitempty"`
	StartRun   *bool `json:"start_run,omitempty"`
	ReviewSpec *bool `json:"review_spec,omitempty"`
}

type AutopilotSettings struct {
	Enabled          *bool     `json:"enabled,omitempty"`
	MaxActiveTasks   *int      `json:"max_active_tasks,omitempty"`
	MaxTasksPerCycle *int      `json:"max_tasks_per_cycle,omitempty"`
	MaxTasksPerDay   *int      `json:"max_tasks_per_day,omitempty"`
	MaxUsagePct      *float64  `json:"max_usage_pct,omitempty"`
	BudgetUSDPerDay  *float64  `json:"budget_usd_per_day,omitempty"`
	IdleInterval     *Duration `json:"idle_interval,omitempty"`
}

func (s *ProjectSettings) Normalize() {
	if s.AI != nil && s.AI.Ping != nil && *s.AI.Ping == (PingSettings{}) {
		a := *s.AI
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

func (s ProjectSettings) Empty() bool {
	s.Normalize()
	return s.Hosts == nil && s.AI == nil && s.Intake == nil && s.Ingest == nil && s.Autopilot == nil &&
		s.ExternalWrites == nil && s.Skills == nil && s.MCPServers == nil
}

func (s ProjectSettings) Canonical() string {
	s.Normalize()
	s.Version, s.UpdatedAt = "", time.Time{}
	if s.Empty() {
		return ""
	}
	b, _ := json.Marshal(s)
	return string(b)
}

func ParseProjectSettings(raw string) (ProjectSettings, error) {
	var s ProjectSettings
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, fmt.Errorf("%s: %w", SettingsFile, err)
	}
	return s, nil
}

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
