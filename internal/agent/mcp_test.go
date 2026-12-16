package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/workspace"
)

func TestMCPConfigPerRun(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	bin := filepath.Join(dir, "claude")
	script := "#!/bin/sh\nfor a in \"$@\"; do echo \"$a\"; done > '" + argsFile + "'\necho \"WS=$DROVER_WORKSPACE\" >> '" + argsFile + "'\n" +
		`echo '{"type":"result","subtype":"success","session_id":"s1","result":"done","num_turns":1,"total_cost_usd":0}'` + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	p := &config.Project{ID: "demo", AI: config.AIConfig{Provider: "claude-code", Binary: bin, PermissionMode: "acceptEdits",
		MCPServers: map[string]config.MCPServer{
			"figcraft": {Command: "${HOME}/bin/figcraft-cli", Args: []string{"mcp", "--automation-write-root", "${DROVER_WORKSPACE}", "${UNKNOWN_X}"},
				Env: map[string]string{"FIGMA_TOKEN": "secret:FIGMA_TOKEN", "LIT": "$HOME"}},
			"docs": {Type: "http", URL: "https://example/mcp", Headers: map[string]string{"Authorization": "secret:DOCS_AUTH"}},
		}}}
	sec := secrets.NewStatic("demo", map[string]string{"FIGMA_TOKEN": "fig-$123", "DOCS_AUTH": "Bearer abc"})
	env := (&workspace.Env{}).Clone().Set("PATH", os.Getenv("PATH")).Set("HOME", "/home/u")
	layout := workspace.NewLayout(dir, "demo")
	if err := layout.Ensure(p); err != nil {
		t.Fatal(err)
	}
	r, err := New(p, layout, env, sec, Extras{})
	if err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(dir, "ws1")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(t.Context(), Request{Prompt: "hi", Dir: ws}, nil); err != nil {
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
	if !strings.HasPrefix(cfgPath, filepath.Join(dir, "projects", "demo", "mcp")+"/") {
		t.Fatalf("no --mcp-config under project dir:\n%s", b)
	}
	if !strings.Contains(string(b), "WS="+ws) {
		t.Fatalf("workspace env missing:\n%s", b)
	}
	st, err := os.Stat(cfgPath)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("stat %v", err)
	}
	var got struct {
		MCPServers map[string]config.MCPServer `json:"mcpServers"`
	}
	raw, _ := os.ReadFile(cfgPath)
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	f := got.MCPServers["figcraft"]
	if f.Type != "stdio" || f.Command != "/home/u/bin/figcraft-cli" ||
		strings.Join(f.Args, " ") != "mcp --automation-write-root "+ws+" ${UNKNOWN_X}" {
		t.Fatalf("figcraft = %+v", f)
	}
	if f.Env["FIGMA_TOKEN"] != "fig-$123" || f.Env["LIT"] != "$HOME" {
		t.Fatalf("env must not be expanded: %+v", f.Env)
	}
	if d := got.MCPServers["docs"]; d.Type != "http" || d.Headers["Authorization"] != "Bearer abc" {
		t.Fatalf("docs = %+v", d)
	}
}

func TestMCPMissingSecretFails(t *testing.T) {
	p := &config.Project{ID: "demo", AI: config.AIConfig{Provider: "claude-code",
		MCPServers: map[string]config.MCPServer{"x": {Command: "x", Env: map[string]string{"T": "secret:NOPE"}}}}}
	if _, err := New(p, workspace.NewLayout(t.TempDir(), "demo"), &workspace.Env{}, secrets.NewStatic("demo", nil), Extras{}); err == nil {
		t.Fatal("expected error for missing secret")
	}
}
