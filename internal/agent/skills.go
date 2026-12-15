package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/skillsrc"
	"github.com/joaovescudero/drover/internal/workspace"
)

type Extras struct {
	Skills      []Skill
	MCPServers  map[string]config.MCPServer
	SkillsCache string
}

type Skill struct {
	Name, Description, Body string
	Dir                     string
	Source                  *config.SkillSource
}

const stampFile = ".drover-source"

type SkillSourceError struct {
	Entry string
	Err   error
}

func (e *SkillSourceError) Error() string { return "skill " + e.Entry + ": " + e.Err.Error() }
func (e *SkillSourceError) Unwrap() error { return e.Err }

type SkillResolver func(ctx context.Context, root, entry string, src config.SkillSource) ([]skillsrc.Skill, error)

var errNotCached = errors.New("not cached")

func cachedOnly(_ context.Context, root, _ string, src config.SkillSource) ([]skillsrc.Skill, error) {
	if s, ok := skillsrc.Cached(root, src); ok {
		return s, nil
	}
	return nil, errNotCached
}

func ProjectSkillsCache(l workspace.Layout) string { return filepath.Join(l.Root, "skills-src") }

func HasSkillSources(p *config.Project, ex Extras) bool {
	for _, s := range p.Skills {
		if s.Source != nil && !s.Disabled {
			return true
		}
	}
	for _, s := range ex.Skills {
		if s.Source != nil {
			return true
		}
	}
	return false
}

func SyncSkills(ctx context.Context, p *config.Project, layout workspace.Layout, ex Extras, resolve SkillResolver, warn func(string)) error {
	if p.AI.Provider != "claude-code" {
		return nil
	}
	skills, err := mergeSkills(ctx, ex, p.Skills, ProjectSkillsCache(layout), resolve, warn)
	if err != nil {
		return err
	}
	keep := func(list []config.SkillSource) map[string]bool {
		m := map[string]bool{}
		for _, s := range list {
			m[skillsrc.Key(s)] = true
		}
		return m
	}
	var own, host []config.SkillSource
	for _, s := range p.Skills {
		if s.Source != nil {
			own = append(own, *s.Source)
		}
	}
	for _, s := range ex.Skills {
		if s.Source != nil {
			host = append(host, *s.Source)
		}
	}
	skillsrc.Prune(ProjectSkillsCache(layout), keep(own), time.Hour)
	if ex.SkillsCache != "" {
		skillsrc.Prune(ex.SkillsCache, keep(host), time.Hour)
	}
	if err := installSkills(claudeConfigDir(p, layout), skills); err != nil {
		return fmt.Errorf("install skills: %w", err)
	}
	return nil
}

func mergeSkills(ctx context.Context, ex Extras, project []config.Skill, projectCache string, resolve SkillResolver, warn func(string)) ([]Skill, error) {
	var out []Skill
	from := map[string]string{}
	add := func(owner string, entries []Skill, root string) error {
		mine := map[string]bool{}
		for _, e := range entries {
			got := []Skill{e}
			if e.Source != nil {
				if root == "" {
					continue
				}
				ss, err := resolve(ctx, root, e.Name, *e.Source)
				if err != nil {
					if errors.Is(err, errNotCached) || ctx.Err() != nil {
						return err
					}
					return &SkillSourceError{Entry: owner + " " + e.Name, Err: err}
				}
				got = got[:0]
				for _, s := range ss {
					got = append(got, Skill{Name: s.Name, Dir: s.Dir})
				}
			}
			for _, s := range got {
				if prev, ok := from[s.Name]; ok {
					if mine[s.Name] && warn != nil {
						warn(fmt.Sprintf("skill %s from %s entry %s ignored: entry %s already provides it", s.Name, owner, e.Name, prev))
					}
					continue
				}
				from[s.Name], mine[s.Name] = e.Name, true
				out = append(out, s)
			}
		}
		return nil
	}
	var own []Skill
	for _, s := range project {
		if !s.Disabled {
			own = append(own, Skill{Name: s.Name, Description: s.Description, Body: s.Body, Source: s.Source})
		}
	}
	if err := add("project", own, projectCache); err != nil {
		return nil, err
	}
	if err := add("host", ex.Skills, ex.SkillsCache); err != nil {
		return nil, err
	}
	return out, nil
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
		stamp, _ := os.ReadFile(filepath.Join(dir, stampFile))
		if s.Dir != "" {
			if string(stamp) != s.Dir {
				if err := installTree(root, s.Name, s.Dir); err != nil {
					return fmt.Errorf("skill %s: %w", s.Name, err)
				}
			}
			now = append(now, s.Name)
			continue
		}
		if stamp != nil {
			os.RemoveAll(dir)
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

func installTree(root, name, src string) error {
	tmp, err := os.MkdirTemp(root, ".tmp-"+name+"-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	t := filepath.Join(tmp, name)
	if err := skillsrc.CopyTree(src, t, nil); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(t, stampFile), []byte(src), 0o600); err != nil {
		return err
	}
	dir := filepath.Join(root, name)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return os.Rename(t, dir)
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
