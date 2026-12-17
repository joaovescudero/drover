package config

import (
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

const settingsProject = `id: demo
tracker: {type: github_issues, owner: o, repo: r, token: secret:T}
hosts: [mac]
ai: {model: opus, mcp_servers: {docs: {command: yaml-docs}, keep: {command: keep}}}
intake: {enabled: true, max_concurrent: 3}
repos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]
`

func settingsFiles(extra string) map[string]string {
	f := map[string]string{"project.yaml": settingsProject, "workflow.yaml": "steps:\n  - {id: implement, type: log}\n"}
	if extra != "" {
		f[SettingsFile] = extra
	}
	return f
}

func ptr[T any](v T) *T { return &v }

func TestApplyProjectSettings(t *testing.T) {
	base, err := BundleFromFiles(settingsFiles(""))
	if err != nil {
		t.Fatal(err)
	}
	if empty := (ProjectSettings{AI: &AISettings{}}).Canonical(); empty != "" {
		t.Fatalf("empty settings canonical = %q", empty)
	}
	ps := ProjectSettings{
		Hosts:          &[]string{},
		AI:             &AISettings{Model: ptr("sonnet"), Timeout: ptr(Duration(time.Hour))},
		Intake:         &IntakeSettings{MaxConcurrent: ptr(1), Enabled: ptr(false)},
		Autopilot:      &AutopilotSettings{LimitOverrides: LimitOverrides{MaxTasksPerDay: ptr(4)}},
		ExternalWrites: &ExternalWrites{Mode: "internal"},
		Skills:         []Skill{{Name: "a", Description: "d", Body: "b"}, {Name: "off", Description: "d", Body: "b", Disabled: true}},
		MCPServers:     map[string]MCPServer{"docs": {Command: "panel-docs"}},
		Version:        "v1",
		UpdatedAt:      time.Now(),
	}
	b, err := BundleFromFiles(settingsFiles(ps.Canonical()))
	if err != nil {
		t.Fatal(err)
	}
	p := b.Project
	if len(p.Hosts) != 0 || p.AI.Model != "sonnet" || p.AI.Timeout.D() != time.Hour || p.Intake.MaxConcurrent != 1 || p.Intake.Enabled ||
		p.Autopilot.MaxTasksPerDay != 4 || p.ExternalWrites.Allow(WriteTaskComments) {
		t.Fatalf("not applied: %+v", p)
	}
	if p.Intake.Interval.D() != 5*time.Minute || p.AI.Provider != "claude-code" {
		t.Fatalf("defaults lost: %+v", p)
	}
	if p.AI.MCPServers["docs"].Command != "panel-docs" || p.AI.MCPServers["keep"].Command != "keep" {
		t.Fatalf("mcp = %+v", p.AI.MCPServers)
	}
	if len(p.Skills) != 1 || p.Skills[0].Name != "a" {
		t.Fatalf("skills = %+v", p.Skills)
	}
	if base.Project.AI.MCPServers["docs"].Command != "yaml-docs" || base.Project.AI.Model != "opus" {
		t.Fatal("base changed")
	}
	if b.Version == base.Version {
		t.Fatal("version must change with settings")
	}
	ps.Version, ps.UpdatedAt = "v2", time.Now().Add(time.Hour)
	b2, _ := BundleFromFiles(settingsFiles(ps.Canonical()))
	if b2.Version != b.Version {
		t.Fatal("hash depends on version/updated_at")
	}
	b3, _ := BundleFromFiles(settingsFiles(""))
	if b3.Version != base.Version {
		t.Fatal("version did not go back")
	}
}

func TestProjectSettingsInvalid(t *testing.T) {
	ps := ProjectSettings{Ingest: &IngestSettings{Enabled: ptr(true)}}
	if _, err := BundleFromFiles(settingsFiles(ps.Canonical())); err == nil || !strings.Contains(err.Error(), "refine_step") {
		t.Fatalf("err = %v", err)
	}
	if _, err := BundleFromFiles(settingsFiles(`{"nope":1}`)); err == nil {
		t.Fatal("unknown field accepted")
	}
	ps = ProjectSettings{ExternalWrites: &ExternalWrites{Mode: "bogus"}}
	if _, err := BundleFromFiles(settingsFiles(ps.Canonical())); err == nil {
		t.Fatal("bad mode accepted")
	}
}

func TestLoadBundleIgnoresSettingsFile(t *testing.T) {
	fsys := fstest.MapFS{}
	for k, v := range settingsFiles(`{"ai":{"model":"haiku"}}`) {
		fsys[k] = &fstest.MapFile{Data: []byte(v)}
	}
	b, err := LoadBundle(fsys)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b.Files[SettingsFile]; ok || b.Project.AI.Model != "opus" {
		t.Fatalf("settings file on disk was used: %+v", b.Project.AI)
	}
}

func TestSettingsKeys(t *testing.T) {
	keys := strings.Join(Keys(ProjectSettings{}), ",")
	for _, k := range []string{"hosts", "ai.quota.max_7d_pct", "ai.ping.times", "intake.interval", "autopilot.enabled",
		"autopilot.idle_interval", "external_writes.mode", "external_writes.pr_comments"} {
		if !strings.Contains(","+keys+",", ","+k+",") {
			t.Errorf("key %s missing from %s", k, keys)
		}
	}
	if strings.Contains(keys, "version") || strings.Contains(keys, "skills") {
		t.Fatalf("non-editable fields listed: %s", keys)
	}
	var ps ProjectSettings
	for _, kv := range [][2]string{{"ai.timeout", "1h"}, {"autopilot.max_usage_pct", "60%"}, {"ai.ping.times", "06:00, 07:00"}, {"external_writes.task_status", "true"}} {
		if err := SetKey(&ps, kv[0], kv[1]); err != nil {
			t.Fatal(err)
		}
	}
	if ps.AI.Timeout.D() != time.Hour || *ps.Autopilot.MaxUsagePct != 60 || len(*ps.AI.Ping.Times) != 2 || !ps.ExternalWrites.Allow(WriteTaskStatus) {
		t.Fatalf("settings = %+v", ps)
	}
	if SetKey(&ps, "intake.max_concurrent", "x") == nil || SetKey(&ps, "tracker.token", "x") == nil || UnsetKey(&ps, "nope") == nil {
		t.Fatal("bad key or value accepted")
	}
	for _, k := range []string{"ai", "autopilot.max_usage_pct", "external_writes"} {
		if err := UnsetKey(&ps, k); err != nil {
			t.Fatal(err)
		}
	}
	if !ps.Empty() {
		t.Fatalf("not cleared: %+v", ps)
	}
}

func TestValidateSkillSources(t *testing.T) {
	ok := []Skill{
		{Name: "pack", Source: &SkillSource{Type: "command", Run: "npx -y skills add o/r -a claude-code -y"}},
		{Name: "repo", Description: "note", Source: &SkillSource{Type: "git", URL: "https://github.com/o/r.git", Path: "skills/"}},
		{Name: "ssh", Source: &SkillSource{Type: "git", URL: "git@github.com:o/r.git", Ref: "v1.2.0"}},
		{Name: "inline", Description: "d", Body: "b"},
	}
	if err := ValidateExtras(ok, nil); err != nil {
		t.Fatal(err)
	}
	if ok[0].Source.Timeout.D() != 5*time.Minute || ok[1].Source.Ref != "main" || ok[1].Source.Path != "skills" {
		t.Fatalf("defaults not filled: %+v %+v", ok[0].Source, ok[1].Source)
	}
	long := strings.Repeat("x", 4<<10+1)
	for _, c := range []struct {
		sk   Skill
		want string
	}{
		{Skill{Name: "a", Source: &SkillSource{Type: "zip"}}, "invalid"},
		{Skill{Name: "a", Source: &SkillSource{}}, "type is required"},
		{Skill{Name: "a", Source: &SkillSource{Type: "command"}}, "run is required"},
		{Skill{Name: "a", Source: &SkillSource{Type: "command", Run: long}}, "run is required"},
		{Skill{Name: "a", Body: "b", Source: &SkillSource{Type: "command", Run: "x"}}, "exclusive"},
		{Skill{Name: "a", Source: &SkillSource{Type: "command", Run: "x", Timeout: Duration(5 * time.Second)}}, "between 10s and 30m"},
		{Skill{Name: "a", Source: &SkillSource{Type: "command", Run: "x", Timeout: Duration(31 * time.Minute)}}, "between 10s and 30m"},
		{Skill{Name: "a", Source: &SkillSource{Type: "git"}}, "url is required"},
		{Skill{Name: "a", Source: &SkillSource{Type: "git", URL: "file:///tmp/x"}}, "must be https://"},
		{Skill{Name: "a", Source: &SkillSource{Type: "git", URL: "https://u:p@h/o/r"}}, "must be https://"},
		{Skill{Name: "a", Source: &SkillSource{Type: "git", URL: "https://h/o/r", Path: "a/../../b"}}, "without .."},
		{Skill{Name: "a", Source: &SkillSource{Type: "git", URL: "https://h/o/r", Path: "/etc"}}, "without .."},
		{Skill{Name: "a", Source: &SkillSource{Type: "git", URL: "https://h/o/r", Ref: "--upload-pack=x"}}, "branch or tag"},
		{Skill{Name: "a", Body: "b"}, "description is required"},
	} {
		if err := ValidateExtras([]Skill{c.sk}, nil); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%+v: err=%v, want %q", c.sk.Source, err, c.want)
		}
	}
}

func TestOverriddenLimitsAreValidatedWhileAutopilotIsOff(t *testing.T) {
	ps := ProjectSettings{Autopilot: &AutopilotSettings{LimitOverrides: LimitOverrides{MaxUsagePct: ptr(0.0)}}}
	base, err := BundleFromFiles(settingsFiles(""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := base.WithSettings(ps); err == nil || !strings.Contains(err.Error(), "autopilot") {
		t.Fatalf("0%% usage cap accepted: %v", err)
	}
}

func TestNormalizeSortsHosts(t *testing.T) {
	ps := ProjectSettings{Hosts: &[]string{"b", "a", "b"}}
	ps.Normalize()
	if got := strings.Join(*ps.Hosts, ","); got != "a,b" {
		t.Fatalf("hosts = %s", got)
	}
}

func TestUnknownSettingsKeyIsRecognisedAsUnknownField(t *testing.T) {
	_, err := parseProjectSettings(`{"no_such_key": 1}`)
	if !IsUnknownFieldErr(err) {
		t.Fatalf("IsUnknownFieldErr(%v) = false", err)
	}
	if _, err := parseProjectSettings(`{"skills": 1}`); IsUnknownFieldErr(err) {
		t.Fatalf("type error reported as unknown field: %v", err)
	}
}

func TestEveryWriteKindHasItsOwnOverride(t *testing.T) {
	for _, kind := range []string{WriteTaskCreate, WriteTaskComments, WriteTaskFields, WriteTaskLabels, WriteTaskStatus, WritePRComments} {
		yes := true
		w := ExternalWrites{Mode: WriteModeInternal}
		f, ok := fieldByJSON(reflect.ValueOf(&w).Elem(), kind)
		if !ok {
			t.Fatalf("%s has no ExternalWrites field", kind)
		}
		f.Set(reflect.ValueOf(&yes))
		if !w.Allow(kind) {
			t.Errorf("%s override ignored", kind)
		}
	}
}
