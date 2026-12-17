package config

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/textutil"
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
		return textutil.TruncateRunes(textutil.OneLine(s.Run), 60)
	case SkillSourceGit:
		u := strings.TrimSuffix(strings.TrimSuffix(s.URL, "/"), ".git")
		if i := strings.LastIndexAny(u, "/:"); i >= 0 {
			if j := strings.LastIndexAny(u[:i], "/:"); j >= 0 {
				u = u[j+1:]
			}
		}
		ref := cmp.Or(s.Ref, DefaultGitRef)
		l := "git " + u + "@" + ref
		if s.Path != "" {
			l += ":" + s.Path
		}
		return l
	}
	return s.Type
}

func (s *SkillSource) Defaults() {
	switch s.Type {
	case SkillSourceCommand:
		if s.Timeout == 0 {
			s.Timeout = Duration(SkillSourceDefaultTimeout)
		}
	case SkillSourceGit:
		s.Ref = cmp.Or(s.Ref, DefaultGitRef)
	}
}

func (s SkillSource) FetchTimeout() time.Duration {
	return cmp.Or(s.Timeout.D(), SkillSourceDefaultTimeout)
}

func (s *SkillSource) Validate() error {
	s.Type = strings.TrimSpace(s.Type)
	s.Run = strings.TrimSpace(s.Run)
	s.URL = strings.TrimSpace(s.URL)
	s.Ref = strings.TrimSpace(s.Ref)
	s.Path = strings.TrimRight(strings.TrimSpace(s.Path), "/")
	switch s.Type {
	case SkillSourceCommand:
		if s.Run == "" || len(s.Run) > 4<<10 {
			return errors.New("source.run is required (up to 4 KB)")
		}
		if s.URL != "" || s.Ref != "" || s.Path != "" {
			return errors.New("source.url, ref and path are for type git")
		}
		s.Defaults()
		if d := s.Timeout.D(); d < 10*time.Second || d > 30*time.Minute {
			return errors.New("source.timeout must be between 10s and 30m")
		}
	case SkillSourceGit:
		if s.Run != "" || s.Timeout != 0 {
			return errors.New("source.run and timeout are for type command")
		}
		if s.URL == "" {
			return errors.New("source.url is required")
		}
		if scheme, err := GitRemoteScheme(s.URL); err != nil || (scheme != "https" && scheme != "ssh") {
			return errors.New("source.url must be https://, ssh:// or git@host:org/repo.git, without credentials")
		}
		s.Defaults()
		if !ValidGitRef(s.Ref) {
			return errors.New("source.ref must be a branch or tag name")
		}
		if filepath.IsAbs(s.Path) || strings.HasPrefix(s.Path, "/") || strings.HasPrefix(s.Path, "\\") || slices.Contains(strings.Split(strings.ReplaceAll(s.Path, "\\", "/"), "/"), "..") {
			return errors.New("source.path must be relative, without ..")
		}
	case "":
		return errors.New("source.type is required (command or git)")
	default:
		return fmt.Errorf("source.type %q invalid (command or git)", s.Type)
	}
	return nil
}

var SkillNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

func ValidateExtras(skills []Skill, mcp map[string]MCPServer) error {
	seen := map[string]bool{}
	for i := range skills {
		sk := &skills[i]
		sk.Name = strings.TrimSpace(sk.Name)
		sk.Description = strings.TrimSpace(sk.Description)
		if !SkillNameRe.MatchString(sk.Name) {
			return fmt.Errorf("skills: name %q invalid (lowercase letters, digits and -, up to 64)", sk.Name)
		}
		if seen[sk.Name] {
			return fmt.Errorf("skills: %q appears twice", sk.Name)
		}
		seen[sk.Name] = true
		if len(sk.Description) > 1024 || strings.ContainsAny(sk.Description, "\r\n") {
			return fmt.Errorf("skills.%s: description must be one line, up to 1024 chars", sk.Name)
		}
		if sk.Source != nil {
			if sk.Body != "" {
				return fmt.Errorf("skills.%s: body and source are exclusive", sk.Name)
			}
			if err := sk.Source.Validate(); err != nil {
				return fmt.Errorf("skills.%s: %w", sk.Name, err)
			}
			continue
		}
		if sk.Description == "" {
			return fmt.Errorf("skills.%s: description is required (one line, up to 1024 chars)", sk.Name)
		}
		if strings.TrimSpace(sk.Body) == "" || len(sk.Body) > 64<<10 {
			return fmt.Errorf("skills.%s: instructions are required (up to 64 KB)", sk.Name)
		}
	}
	if len(skills) > 50 || len(mcp) > 50 {
		return fmt.Errorf("at most 50 skills and 50 MCP servers")
	}
	return validateMCPServers("mcp_servers", mcp)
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
	Enabled *bool `json:"enabled,omitempty"`
	LimitOverrides
}

func (s *ProjectSettings) SetLimits(o LimitOverrides, reset bool) {
	a := AutopilotSettings{}
	if s.Autopilot != nil {
		a = *s.Autopilot
	}
	if reset {
		a.LimitOverrides = LimitOverrides{}
	}
	a.LimitOverrides = a.LimitOverrides.Update(o)
	s.Autopilot = &a
}

func (s *ProjectSettings) Normalize() {
	if s.Hosts != nil {
		hs := textutil.NonNil(slices.Compact(slices.Sorted(slices.Values(*s.Hosts))))
		s.Hosts = &hs
	}
	if s.AI != nil {
		a := *s.AI
		dropZero(&a.Ping)
		dropZero(&a.Quota)
		s.AI = &a
	}
	dropZero(&s.AI)
	dropZero(&s.Intake)
	dropZero(&s.Ingest)
	dropZero(&s.Autopilot)
	if len(s.Skills) == 0 {
		s.Skills = nil
	}
	if len(s.MCPServers) == 0 {
		s.MCPServers = nil
	}
}

func (s *ProjectSettings) Validate() error {
	s.Normalize()
	return ValidateExtras(s.Skills, s.MCPServers)
}

func (b *Bundle) WithSettings(s ProjectSettings) (*Bundle, error) {
	raw := s.Canonical()
	if raw == "" {
		return b, nil
	}
	files := maps.Clone(b.Files)
	files[SettingsFile] = raw
	return BundleFromFiles(files)
}

func dropZero[T comparable](p **T) {
	var zero T
	if *p != nil && **p == zero {
		*p = nil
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

func parseProjectSettings(raw string) (ProjectSettings, error) {
	var s ProjectSettings
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, fmt.Errorf("%s: %w", SettingsFile, err)
	}
	return s, nil
}

func (b *Bundle) LimitOverrides() LimitOverrides {
	raw, ok := b.Files[SettingsFile]
	if !ok {
		return LimitOverrides{}
	}
	ps, _ := parseProjectSettings(raw)
	if ps.Autopilot == nil {
		return LimitOverrides{}
	}
	return ps.Autopilot.LimitOverrides
}

func (s ProjectSettings) applyTo(p *Project) {
	overlay(p, s)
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
