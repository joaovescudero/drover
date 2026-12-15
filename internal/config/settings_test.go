package config

import (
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
	// nil fields keep project.yaml
	if empty := (ProjectSettings{AI: &AISettings{}}).Canonical(); empty != "" {
		t.Fatalf("empty settings canonical = %q", empty)
	}
	ps := ProjectSettings{
		Hosts:          &[]string{},
		AI:             &AISettings{Model: ptr("sonnet"), Timeout: ptr(Duration(time.Hour))},
		Intake:         &IntakeSettings{MaxConcurrent: ptr(1), Enabled: ptr(false)},
		Autopilot:      &AutopilotSettings{MaxTasksPerDay: ptr(4)},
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
	// Version/UpdatedAt are not part of the hash.
	ps.Version, ps.UpdatedAt = "v2", time.Now().Add(time.Hour)
	b2, _ := BundleFromFiles(settingsFiles(ps.Canonical()))
	if b2.Version != b.Version {
		t.Fatal("hash depends on version/updated_at")
	}
	// Removing the settings goes back to the file-only hash.
	b3, _ := BundleFromFiles(settingsFiles(""))
	if b3.Version != base.Version {
		t.Fatal("version did not go back")
	}
}

func TestProjectSettingsInvalid(t *testing.T) {
	// review_spec on ingest needs a refine step in the workflow.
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
