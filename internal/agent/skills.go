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

// Extras are what a worker host adds to every agent run on top of the
// project's config (worker settings edited from the dashboard).
type Extras struct {
	Skills     []Skill
	MCPServers map[string]config.MCPServer
}

// Skill is a Claude Code skill: installed as <config dir>/skills/<name>/SKILL.md.
type Skill struct {
	Name, Description, Body string
}

// managedFile lists the skill dirs drover wrote, so it removes only
// its own skills and never touches ones the user installed by hand.
const managedFile = ".drover-managed.json"

var skillsMu sync.Mutex

// installSkills makes <cfgDir>/skills hold exactly the given managed skills.
// A skill dir that exists but was not written by drover is left
// alone (the user's own skill wins).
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
			continue // user's own skill with the same name
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		desc, _ := json.Marshal(s.Description) // a JSON string is valid YAML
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
