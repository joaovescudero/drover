package worker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/fsutil"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/secrets"
)

type Config struct {
	Server            string        `yaml:"server"`
	Token             string        `yaml:"token"`
	Name              string        `yaml:"name"`
	DataDir           string        `yaml:"data_dir"`
	Projects          []string      `yaml:"projects"`
	Capacity          int           `yaml:"capacity"`
	AgentSlots        int           `yaml:"agent_slots"`
	KeepAwake         *bool         `yaml:"keep_awake"`
	AutoUpdate        *bool         `yaml:"auto_update"`
	CleanupWorkspaces *bool         `yaml:"cleanup_workspaces"`
	HeartbeatInterval time.Duration `yaml:"-"`
	ResultBackoff     time.Duration `yaml:"-"`
}

const DefaultDataDir = "~/.drover"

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
	c.DataDir = fsutil.ExpandHome(cmp.Or(c.DataDir, DefaultDataDir))
	if !filepath.IsAbs(c.DataDir) {
		c.DataDir = filepath.Join(filepath.Dir(path), c.DataDir)
	}
	return &c, nil
}

func (c *Config) APIClient() (*client.Client, error) {
	tok, err := secrets.ResolveRef(c.Token)
	if err != nil {
		return nil, fmt.Errorf("worker token: %w", err)
	}
	if tok == "" {
		return nil, errors.New("worker token is empty")
	}
	return client.New(c.Server, tok), nil
}

func ProjectBundle(ctx context.Context, cfg *Config, project string) (*config.Bundle, error) {
	api, err := cfg.APIClient()
	if err != nil {
		return nil, err
	}
	files, err := bundleFiles(ctx, api, project)
	if err != nil {
		return nil, err
	}
	return config.BundleFromFiles(files)
}

func bundleFiles(ctx context.Context, api *client.Client, project string) (map[string]string, error) {
	var raw protocol.BundleResponse
	_, err := api.Do(ctx, "GET", client.Pathf("/api/worker/bundle/%s", project), nil, &raw)
	return raw.Files, err
}
