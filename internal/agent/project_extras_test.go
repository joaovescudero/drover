package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/skillsrc"
	"github.com/joaovescudero/drover/internal/workspace"
)

// Project skills and MCP servers (dashboard settings) win over the host's.
func TestProjectExtrasWinOverHost(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	bin := filepath.Join(dir, "claude")
	script := "#!/bin/sh\nfor a in \"$@\"; do echo \"$a\"; done > '" + argsFile + "'\n" +
		`echo '{"type":"result","subtype":"success","session_id":"s1","result":"done","num_turns":1,"total_cost_usd":0}'` + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	p := &config.Project{ID: "demo", AI: config.AIConfig{Provider: "claude-code", Binary: bin,
		MCPServers: map[string]config.MCPServer{"docs": {Command: "project-docs"}}}}
	ps := config.ProjectSettings{
		Skills: []config.Skill{
			{Name: "style", Description: "project", Body: "project body"},
			{Name: "off", Description: "d", Body: "b", Disabled: true},
		},
		MCPServers: map[string]config.MCPServer{"docs": {Command: "panel-docs"}, "extra": {Command: "panel-extra"}},
	}
	config.ApplyProjectSettings(p, ps)
	host := Extras{
		Skills:     []Skill{{Name: "style", Description: "host", Body: "host body"}, {Name: "hostonly", Description: "h", Body: "h"}},
		MCPServers: map[string]config.MCPServer{"docs": {Command: "host-docs"}, "hostmcp": {Command: "host-only"}},
	}
	layout := workspace.NewLayout(dir, "demo")
	env := (&workspace.Env{}).Clone().Set("PATH", os.Getenv("PATH"))
	r, err := New(p, layout, env, secrets.NewStatic("demo", nil), host)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(t.Context(), Request{Prompt: "hi", Dir: dir}, nil); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(argsFile)
	args := strings.Split(strings.TrimSpace(string(b)), "\n")
	var cfgPath string
	for i, a := range args {
		if a == "--mcp-config" && i+1 < len(args) {
			cfgPath = args[i+1]
		}
	}
	var got struct {
		MCPServers map[string]config.MCPServer `json:"mcpServers"`
	}
	raw, _ := os.ReadFile(cfgPath)
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("mcp config %q: %v", cfgPath, err)
	}
	m := got.MCPServers
	if m["docs"].Command != "panel-docs" || m["extra"].Command != "panel-extra" || m["hostmcp"].Command != "host-only" {
		t.Fatalf("mcp = %+v", m)
	}
	skills := filepath.Join(layout.ClaudeDir(), "skills")
	if b, _ := os.ReadFile(filepath.Join(skills, "style", "SKILL.md")); !strings.Contains(string(b), "project body") {
		t.Fatalf("style skill = %q, want the project's", b)
	}
	if _, err := os.Stat(filepath.Join(skills, "hostonly", "SKILL.md")); err != nil {
		t.Fatalf("host skill missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(skills, "off")); !os.IsNotExist(err) {
		t.Fatalf("disabled project skill installed: %v", err)
	}
}

// New installs external entries from their cache only; one not fetched yet
// leaves the installed skills alone (the run's first step syncs them).
func TestNewUsesCachedSkillSources(t *testing.T) {
	dir := t.TempDir()
	layout := workspace.NewLayout(dir, "demo")
	src := &config.SkillSource{Type: "command", Run: "true"}
	p := &config.Project{ID: "demo", AI: config.AIConfig{Provider: "claude-code", Binary: "claude"},
		Skills: []config.Skill{{Name: "style", Description: "d", Body: "b"}, {Name: "pack", Source: src}}}
	skills := filepath.Join(layout.ClaudeDir(), "skills")
	if _, err := New(p, layout, &workspace.Env{}, secrets.NewStatic("demo", nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(skills); !os.IsNotExist(err) {
		t.Fatalf("installed without the external entry cached: %v", err)
	}
	cache := filepath.Join(ProjectSkillsCache(layout), skillsrc.Key(*src))
	os.MkdirAll(filepath.Join(cache, "ext"), 0o700)
	os.WriteFile(filepath.Join(cache, "ext", "SKILL.md"), []byte("---\nname: ext\ndescription: d\n---\n"), 0o600)
	os.WriteFile(filepath.Join(cache, ".drover-skills.json"), []byte(`["ext"]`), 0o600)
	if _, err := New(p, layout, &workspace.Env{}, secrets.NewStatic("demo", nil)); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"style", "ext"} {
		if _, err := os.Stat(filepath.Join(skills, n, "SKILL.md")); err != nil {
			t.Fatalf("%s: %v", n, err)
		}
	}
}
