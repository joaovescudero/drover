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
	"github.com/joaovescudero/drover/internal/textutil"
	"github.com/joaovescudero/drover/internal/workspace"
)

type Extras struct {
	Skills      []config.Skill
	MCPServers  map[string]config.MCPServer
	SkillsCache string
}

type resolvedSkill struct {
	Name, Description, Body string
	Dir                     string
}

const (
	managedFile = ".drover-managed.json"
	stampFile   = ".drover-source"
)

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

func HasSkillSources(p *config.Project, ex Extras) bool {
	has := func(s config.Skill) bool { return s.Source != nil && !s.Disabled }
	return slices.ContainsFunc(p.Skills, has) || slices.ContainsFunc(ex.Skills, has)
}

func SyncSkills(ctx context.Context, p *config.Project, layout workspace.Layout, ex Extras, resolve SkillResolver, warn func(string)) error {
	if p.AI.Provider != config.ProviderClaudeCode {
		return nil
	}
	skills, err := mergeSkills(ctx, p.Skills, ex, layout.SkillsSrc(), resolve, warn)
	if err != nil {
		return err
	}
	keep := func(list []config.Skill, disabled bool) map[string]bool {
		m := map[string]bool{}
		for _, s := range list {
			if s.Source != nil && (disabled || !s.Disabled) {
				m[skillsrc.Key(*s.Source)] = true
			}
		}
		return m
	}
	skillsrc.Prune(layout.SkillsSrc(), keep(p.Skills, true), time.Hour)
	if ex.SkillsCache != "" {
		skillsrc.Prune(ex.SkillsCache, keep(ex.Skills, false), time.Hour)
	}
	if err := installSkills(ConfigDir(p.AI, layout), skills); err != nil {
		return fmt.Errorf("install skills: %w", err)
	}
	return nil
}

func mergeSkills(ctx context.Context, project []config.Skill, host Extras, projectCache string, resolve SkillResolver, warn func(string)) ([]resolvedSkill, error) {
	var out []resolvedSkill
	from := map[string]string{}
	add := func(owner string, entries []config.Skill, root string) error {
		mine := map[string]bool{}
		for _, e := range entries {
			if e.Disabled {
				continue
			}
			got := []resolvedSkill{{Name: e.Name, Description: e.Description, Body: e.Body}}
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
					got = append(got, resolvedSkill{Name: s.Name, Dir: s.Dir})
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
	if err := add("project", project, projectCache); err != nil {
		return nil, err
	}
	if err := add("host", host.Skills, host.SkillsCache); err != nil {
		return nil, err
	}
	return out, nil
}

var skillsMu sync.Mutex

func installSkills(cfgDir string, skills []resolvedSkill) error {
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
		if err := textutil.WriteFileAtomic(filepath.Join(dir, "SKILL.md"), []byte(body), 0o600); err != nil {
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
	return textutil.WriteFileAtomic(filepath.Join(root, managedFile), b, 0o600)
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
