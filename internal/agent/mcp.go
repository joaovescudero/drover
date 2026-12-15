package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/secrets"
)

// WorkspaceVar names the run's checkout in MCP command/args/url and in the
// agent's environment.
const WorkspaceVar = "DROVER_WORKSPACE"

// isRef reports whether v is a whole secret reference.
func isRef(v string) bool {
	for _, p := range []string{"secret:", "file:", "osenv:"} {
		if strings.HasPrefix(v, p) {
			return true
		}
	}
	return false
}

func resolveMap(m map[string]string, sec *secrets.Resolver) (map[string]string, error) {
	if len(m) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		if isRef(v) {
			r, err := sec.Resolve(v)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", k, err)
			}
			v = r
		}
		out[k] = v
	}
	return out, nil
}

// resolveMCP resolves the secret refs in env/headers of every server.
func resolveMCP(servers map[string]config.MCPServer, sec *secrets.Resolver) (map[string]config.MCPServer, error) {
	if len(servers) == 0 {
		return nil, nil
	}
	out := map[string]config.MCPServer{}
	for name, m := range servers {
		env, err := resolveMap(m.Env, sec)
		if err != nil {
			return nil, fmt.Errorf("mcp server %s env %v", name, err)
		}
		hdr, err := resolveMap(m.Headers, sec)
		if err != nil {
			return nil, fmt.Errorf("mcp server %s header %v", name, err)
		}
		m.Env, m.Headers = env, hdr
		if m.Type == "" {
			m.Type = "stdio"
		}
		out[name] = m
	}
	return out, nil
}

// writeMCPConfig writes servers for one run to <dir>/mcp/<hash>.json (0600)
// after expanding ${VAR} in command, args and url with lookup (unknown
// variables are left for Claude Code). Env and header values are not
// expanded: they hold resolved secrets.
func writeMCPConfig(servers map[string]config.MCPServer, dir, workspace string, lookup func(string) (string, bool)) (string, error) {
	if len(servers) == 0 {
		return "", nil
	}
	expand := func(s string) string {
		return os.Expand(s, func(k string) string {
			if v, ok := lookup(k); ok {
				return v
			}
			return "${" + k + "}"
		})
	}
	out := map[string]config.MCPServer{}
	for name, m := range servers {
		m.Command, m.URL = expand(m.Command), expand(m.URL)
		args := make([]string, len(m.Args))
		for i, a := range m.Args {
			args[i] = expand(a)
		}
		m.Args = args
		out[name] = m
	}
	b, err := json.MarshalIndent(map[string]any{"mcpServers": out}, "", "  ")
	if err != nil {
		return "", err
	}
	dir = filepath.Join(dir, "mcp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(workspace))
	path := filepath.Join(dir, hex.EncodeToString(sum[:8])+".json")
	tmp, err := os.CreateTemp(dir, ".mcp-*.json")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	return path, os.Rename(tmp.Name(), path)
}
