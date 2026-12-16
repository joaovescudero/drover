package agent

import (
	"cmp"
	"os"
	"os/exec"
	"strings"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/workspace"
)

const DefaultBinary = "claude"

const GitPushTool = "Bash(git push:*)"

func QuickModel(ai config.AIConfig) string {
	if ai.Provider == config.ProviderClaudeCode {
		return "haiku"
	}
	return ""
}

const (
	envConfigDir  = "CLAUDE_CONFIG_DIR"
	envOAuthToken = "CLAUDE_CODE_OAUTH_TOKEN"
	envAPIKey     = "ANTHROPIC_API_KEY"
)

func ConfigDir(ai config.AIConfig, layout workspace.Layout) string {
	return cmp.Or(ai.ConfigDir, layout.ClaudeDir())
}

func LoginCommand(ai config.AIConfig, layout workspace.Layout, args ...string) (*exec.Cmd, string, error) {
	dir := ConfigDir(ai, layout)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, "", err
	}
	c := exec.Command(cmp.Or(ai.Binary, DefaultBinary), args...)
	c.Env = []string{envConfigDir + "=" + dir}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if k != envConfigDir && k != envOAuthToken && k != envAPIKey {
			c.Env = append(c.Env, kv)
		}
	}
	return c, dir, nil
}
