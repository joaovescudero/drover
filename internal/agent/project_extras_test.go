package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/workspace"
)

// Project skills and MCP servers (dashboard settings) win over the host's.
func TestProjectExtrasWinOverHost(t *testing.T) {
	dir := t.TempDir()
	p := &config.Project{ID: "demo", AI: config.AIConfig{Provider: "claude-code", Binary: "claude",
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
	r, err := New(p, layout, &workspace.Env{}, secrets.NewStatic("demo", nil), host)
	if err != nil {
		t.Fatal(err)
	}
	cc := r.(*ClaudeCode)
	if cc.mcp["docs"].Command != "panel-docs" || cc.mcp["extra"].Command != "panel-extra" || cc.mcp["hostmcp"].Command != "host-only" {
		t.Fatalf("mcp = %+v", cc.mcp)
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
