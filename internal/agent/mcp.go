package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/textutil"
)

const WorkspaceVar = "DROVER_WORKSPACE"

func resolveMap(m map[string]string, sec *secrets.Resolver) (map[string]string, error) {
	if len(m) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		r, err := sec.Resolve(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", k, err)
		}
		out[k] = r
	}
	return out, nil
}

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
	sum := sha256.Sum256([]byte(workspace))
	path := filepath.Join(dir, hex.EncodeToString(sum[:8])+".json")
	return path, textutil.WriteFileAtomic(path, b, 0o600)
}
