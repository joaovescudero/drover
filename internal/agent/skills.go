package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/joaovescudero/drover/internal/config"
)

type Extras struct {
	Skills     []Skill
	MCPServers map[string]config.MCPServer
}

type Skill struct {
	Name, Description, Body string
}

const managedFile = ".drover-managed.json"

var skillsMu sync.Mutex

func installSkills(cfgDir string, skills []Skill) error {
	skillsMu.Lock()
	defer skillsMu.Unlock()
	root := filepath.Join(cfgDir, "skills")
	var managed []string
	if b, err := os.ReadFile(filepath.Join(root, managedFile)); err == nil {
		json.Unmarshal(b, &managed)
	}
	if len(skills) == 0 && len(managed) == 0 {
		return nil
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	var now []string
	for _, s := range skills {
		if s.Name == "" || strings.ContainsAny(s.Name, `/\.`) {
			continue
		}
		dir := filepath.Join(root, s.Name)
		if _, err := os.Stat(dir); err == nil && !slices.Contains(managed, s.Name) {
			continue
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		desc, _ := json.Marshal(s.Description)
		body := fmt.Sprintf("---\nname: %s\ndescription: %s\n---\n\n%s\n", s.Name, desc, strings.TrimSpace(s.Body))
		if err := writeFileAtomic(filepath.Join(dir, "SKILL.md"), []byte(body)); err != nil {
			return err
		}
		now = append(now, s.Name)
	}
	for _, old := range managed {
		if !slices.Contains(now, old) && !strings.ContainsAny(old, `/\.`) && old != "" {
			os.RemoveAll(filepath.Join(root, old))
		}
	}
	b, _ := json.Marshal(now)
	return writeFileAtomic(filepath.Join(root, managedFile), b)
}

func writeFileAtomic(path string, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
