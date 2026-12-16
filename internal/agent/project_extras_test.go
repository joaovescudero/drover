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

func TestProjectExtrasWinOverHost(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	bin := filepath.Join(dir, "claude")
	script := "#!/bin/sh\nfor a in \"$@\"; do echo \"$a\"; done > '" + argsFile + "'\n" +
		`echo '{"type":"result","subtype":"success","session_id":"s1","result":"done","num_turns":1,"total_cost_usd":0}'` + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	p := &config.Project{ID: "demo", AI: config.AIConfig{Provider: "claude-code", Binary: bin, PermissionMode: "acceptEdits",
		MCPServers: map[string]config.MCPServer{"docs": {Command: "panel-docs"}, "extra": {Command: "panel-extra"}}},
		Skills: []config.Skill{{Name: "style", Description: "project", Body: "project body"}, {Name: "off", Description: "x", Body: "x", Disabled: true}}}
	host := Extras{
		Skills:     []config.Skill{{Name: "style", Description: "host", Body: "host body"}, {Name: "hostonly", Description: "h", Body: "h"}, {Name: "hostoff", Description: "h", Body: "h", Disabled: true}},
		MCPServers: map[string]config.MCPServer{"docs": {Command: "host-docs"}, "hostmcp": {Command: "host-only"}},
	}
	layout := workspace.NewLayout(dir, "demo")
	if err := layout.Ensure(p); err != nil {
		t.Fatal(err)
	}
	env := (&workspace.Env{}).Clone().Set("PATH", os.Getenv("PATH"))
	r, err := New(p, layout, env, secrets.NewStatic("demo", nil), host)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(t.Context(), Request{Prompt: "hi", Dir: dir}, nil); err != nil {
		t.Fatal(err)
	}
	mcp := mcpServersPassed(t, argsFile)
	if mcp["docs"].Command != "panel-docs" || mcp["extra"].Command != "panel-extra" || mcp["hostmcp"].Command != "host-only" {
		t.Fatalf("mcp = %+v", mcp)
	}
	skills := filepath.Join(layout.ClaudeDir(), "skills")
	if b, _ := os.ReadFile(filepath.Join(skills, "style", "SKILL.md")); !strings.Contains(string(b), "project body") {
		t.Fatalf("style skill = %q, want the project's", b)
	}
	if _, err := os.Stat(filepath.Join(skills, "hostonly", "SKILL.md")); err != nil {
		t.Fatalf("host skill missing: %v", err)
	}
	for _, off := range []string{"off", "hostoff"} {
		if _, err := os.Stat(filepath.Join(skills, off)); !os.IsNotExist(err) {
			t.Errorf("disabled skill %s installed (err %v)", off, err)
		}
	}
}

func mcpServersPassed(t *testing.T, argsFile string) map[string]config.MCPServer {
	t.Helper()
	b, _ := os.ReadFile(argsFile)
	args := strings.Split(strings.TrimSpace(string(b)), "\n")
	var cfgPath string
	for i, a := range args {
		if a == "--mcp-config" && i+1 < len(args) {
			cfgPath = args[i+1]
		}
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("no readable --mcp-config in args:\n%s", b)
	}
	var got struct {
		MCPServers map[string]config.MCPServer `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	return got.MCPServers
}

func TestNewUsesCachedSkillSources(t *testing.T) {
	dir := t.TempDir()
	layout := workspace.NewLayout(dir, "demo")
	src := &config.SkillSource{Type: "command", Run: "true"}
	p := &config.Project{ID: "demo", AI: config.AIConfig{Provider: "claude-code", Binary: "claude"},
		Skills: []config.Skill{{Name: "style", Description: "d", Body: "b"}, {Name: "pack", Source: src}}}
	skills := filepath.Join(layout.ClaudeDir(), "skills")
	if _, err := New(p, layout, &workspace.Env{}, secrets.NewStatic("demo", nil), Extras{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(skills); !os.IsNotExist(err) {
		t.Fatalf("installed without the external entry cached: %v", err)
	}
	cache := filepath.Join(layout.SkillsSrc(), skillsrc.Key(*src))
	os.MkdirAll(filepath.Join(cache, "ext"), 0o700)
	os.WriteFile(filepath.Join(cache, "ext", "SKILL.md"), []byte("---\nname: ext\ndescription: d\n---\n"), 0o600)
	os.WriteFile(filepath.Join(cache, ".drover-skills.json"), []byte(`["ext"]`), 0o600)
	if _, err := New(p, layout, &workspace.Env{}, secrets.NewStatic("demo", nil), Extras{}); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"style", "ext"} {
		if _, err := os.Stat(filepath.Join(skills, n, "SKILL.md")); err != nil {
			t.Fatalf("%s: %v", n, err)
		}
	}
}
