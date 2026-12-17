package server

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/joaovescudero/drover/internal/fsutil"
	"github.com/joaovescudero/drover/internal/secrets"
)

type Config struct {
	Listen            string                `yaml:"listen"`
	DataDir           string                `yaml:"data_dir"`
	ProjectsDir       string                `yaml:"projects_dir"`
	AdminToken        string                `yaml:"admin_token"`
	Workers           map[string]string     `yaml:"workers"`
	ErrorReports      *ErrorReportsConfig   `yaml:"error_reports"`
	WorkerBinariesDir *string               `yaml:"worker_binaries_dir"`
	Push              *PushConfig           `yaml:"push"`
	ProjectsSource    *ProjectsSourceConfig `yaml:"projects_source"`
	WebDir            string                `yaml:"web_dir"`
	Version           string                `yaml:"-"`
}

func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	base := filepath.Dir(path)
	abs := func(p, def string) string {
		if p == "" {
			p = def
		}
		p = fsutil.ExpandHome(p)
		if !filepath.IsAbs(p) {
			p = filepath.Join(base, p)
		}
		return p
	}
	c.DataDir = abs(c.DataDir, "data")
	c.ProjectsDir = abs(c.ProjectsDir, "projects")
	if c.WebDir != "" {
		c.WebDir = abs(c.WebDir, "")
	}
	if c.WorkerBinariesDir != nil && *c.WorkerBinariesDir != "" {
		d := abs(*c.WorkerBinariesDir, "")
		c.WorkerBinariesDir = &d
	}
	if c.Push != nil && c.Push.APNs != nil && c.Push.APNs.KeyFile != "" {
		c.Push.APNs.KeyFile = abs(c.Push.APNs.KeyFile, "")
	}
	if ps := c.ProjectsSource; ps != nil {
		if a := ps.Auth; a != nil {
			if a.SSHKey != "" {
				a.SSHKey = abs(a.SSHKey, "")
			}
			if a.KnownHosts != "" {
				a.KnownHosts = abs(a.KnownHosts, "")
			}
		}
		if err := ps.validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	if c.Listen == "" {
		c.Listen = DefaultListen
	}
	return &c, nil
}

const DefaultListen = "127.0.0.1:7420"

func (s *Server) configGrace() time.Duration {
	if c := s.cfg.ErrorReports; c != nil && c.ConfigGrace > 0 {
		return c.ConfigGrace.D()
	}
	return defaultConfigGrace
}

func resolveTokens(cfg *Config) (string, map[string]string, error) {
	admin, err := secrets.ResolveRef(cfg.AdminToken)
	if err == nil && len(admin) < 16 {
		err = fmt.Errorf("%s resolved to %d chars", cfg.AdminToken, len(admin))
	}
	if err != nil {
		return "", nil, fmt.Errorf("admin_token must resolve to >=16 chars (use osenv:NAME or file:/path): %v", err)
	}
	workers := make(map[string]string, len(cfg.Workers))
	for _, id := range slices.Sorted(maps.Keys(cfg.Workers)) {
		ref := cfg.Workers[id]
		tok, err := secrets.ResolveRef(ref)
		if err == nil && len(tok) < 16 {
			err = fmt.Errorf("%s resolved to %d chars", ref, len(tok))
		}
		if err != nil {
			return "", nil, fmt.Errorf("worker %s token must resolve to >=16 chars: %v", id, err)
		}
		if tok == admin {
			return "", nil, fmt.Errorf("worker %s token is the same as admin_token; each worker needs its own token", id)
		}
		if prev, ok := workers[tok]; ok {
			return "", nil, fmt.Errorf("workers %s and %s resolve to the same token; each worker needs its own token", prev, id)
		}
		workers[tok] = id
	}
	return admin, workers, nil
}
