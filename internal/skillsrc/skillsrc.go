// Package skillsrc materializes external skill entries (config.SkillSource):
// it runs the entry's command (or clones its git repository) in a temp dir,
// collects the skill dirs it produced and keeps them in a cache keyed by the
// entry's content, so later runs reuse them until the entry changes.
package skillsrc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/joaovescudero/drover/internal/config"
)

// MaxBytes bounds the total size of the files one entry produces.
const MaxBytes = 20 << 20

// NameRe is a valid skill directory name.
var NameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// markerFile is written in a cache dir after it is complete: a dir without
// it (crash mid-fetch) is not a valid cache.
const markerFile = ".drover-skills.json"

// Skill is one skill a source produced, materialized in Dir.
type Skill struct {
	Name, Dir string
}

// Runner runs script with bash in dir, with env set on top of the steps'
// environment, and returns its combined output (secrets redacted).
type Runner func(ctx context.Context, dir, script string, env map[string]string, timeout time.Duration) (string, error)

// Key identifies the content of a source: changing any of these fields makes
// the entry fetch again.
func Key(src config.SkillSource) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{src.Type, src.Run, src.URL, src.Ref, src.Path}, "\x00")))
	return hex.EncodeToString(sum[:8])
}

// Cached returns the skills of the valid cache of src under root.
func Cached(root string, src config.SkillSource) ([]Skill, bool) {
	dir := filepath.Join(root, Key(src))
	b, err := os.ReadFile(filepath.Join(dir, markerFile))
	if err != nil {
		return nil, false
	}
	var names []string
	if json.Unmarshal(b, &names) != nil || len(names) == 0 {
		return nil, false
	}
	out := make([]Skill, 0, len(names))
	for _, n := range names {
		if !NameRe.MatchString(n) {
			return nil, false
		}
		if fi, err := os.Stat(filepath.Join(dir, n, "SKILL.md")); err != nil || !fi.Mode().IsRegular() {
			return nil, false
		}
		out = append(out, Skill{Name: n, Dir: filepath.Join(dir, n)})
	}
	now := time.Now()
	os.Chtimes(filepath.Join(dir, markerFile), now, now) // last use, for Prune
	return out, true
}

// locks serialise fetches of the same cache dir across the runs of this
// worker process: two runs starting together fetch once.
var locks sync.Map // path -> chan struct{}

func lockOf(k string) chan struct{} {
	ch, _ := locks.LoadOrStore(k, make(chan struct{}, 1))
	return ch.(chan struct{})
}

// Ensure returns the skills of src, fetching them into the cache under root
// when there is no valid cache yet.
func Ensure(ctx context.Context, root string, src config.SkillSource, run Runner) ([]Skill, error) {
	key := Key(src)
	l := lockOf(filepath.Join(root, key))
	select {
	case l <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-l }()
	if s, ok := Cached(root, src); ok {
		return s, nil
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp(root, ".tmp-"+key+"-")
	if err != nil {
		return nil, err
	}
	defer removeAll(tmp)
	found, err := fetch(ctx, tmp, src, run)
	if err != nil {
		return nil, err
	}
	out := filepath.Join(tmp, "out")
	if err := os.Mkdir(out, 0o700); err != nil {
		return nil, err
	}
	budget := int64(MaxBytes)
	var names []string
	for _, f := range found {
		if err := CopyTree(f.Dir, filepath.Join(out, f.Name), &budget); err != nil {
			return nil, err
		}
		names = append(names, f.Name)
	}
	dst := filepath.Join(root, key)
	removeAll(dst) // an incomplete earlier attempt (no marker)
	if err := os.Rename(out, dst); err != nil {
		return nil, err
	}
	b, _ := json.Marshal(names)
	if err := os.WriteFile(filepath.Join(dst, markerFile), b, 0o600); err != nil {
		return nil, err
	}
	s, ok := Cached(root, src)
	if !ok {
		return nil, errors.New("cache written but not readable")
	}
	return s, nil
}

// Prune removes the cache dirs under root whose key is not in keep and that
// were not used for minAge (an older run may still be about to copy one).
func Prune(root string, keep map[string]bool, minAge time.Duration) {
	ents, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range ents {
		n := e.Name()
		dir := filepath.Join(root, n)
		if keep[n] {
			continue
		}
		if fi, err := os.Stat(filepath.Join(dir, markerFile)); err == nil {
			if time.Since(fi.ModTime()) < minAge {
				continue
			}
		} else if fi, err := e.Info(); err != nil || time.Since(fi.ModTime()) < minAge {
			continue // a fetch in progress (.tmp-*) or one that just failed
		}
		l := lockOf(dir)
		select {
		case l <- struct{}{}:
			removeAll(dir)
			<-l
		default:
		}
	}
}

// fetch runs the source in tmp and returns the skill dirs it produced.
func fetch(ctx context.Context, tmp string, src config.SkillSource, run Runner) ([]Skill, error) {
	timeout := src.Timeout.D()
	if timeout <= 0 {
		timeout = config.SkillSourceDefaultTimeout
	}
	cwd, home := filepath.Join(tmp, "cwd"), filepath.Join(tmp, "home")
	for _, d := range []string{cwd, home} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	switch src.Type {
	case config.SkillSourceCommand:
		// A throwaway HOME (and config dirs): `-g` installs and tool caches
		// land in tmp, never in the real or the project's HOME.
		env := map[string]string{
			"HOME": home, "USERPROFILE": home, "CLAUDE_CONFIG_DIR": filepath.Join(home, ".claude"),
			"XDG_CONFIG_HOME": filepath.Join(home, ".config"), "XDG_CACHE_HOME": filepath.Join(home, ".cache"),
			"XDG_DATA_HOME": filepath.Join(home, ".local", "share"), "XDG_STATE_HOME": filepath.Join(home, ".local", "state"),
			"CI": "1",
		}
		out, err := runCmd(ctx, run, cwd, src.Run, env, timeout)
		if err != nil {
			return nil, err
		}
		var found []Skill
		seen := map[string]bool{}
		for _, base := range []string{filepath.Join(cwd, ".claude", "skills"), filepath.Join(home, ".claude", "skills")} {
			fs, err := collectDir(tmp, base)
			if err != nil {
				return nil, err
			}
			for _, f := range fs {
				if !seen[f.Name] {
					seen[f.Name] = true
					found = append(found, f)
				}
			}
		}
		if len(found) == 0 {
			return nil, fmt.Errorf("the command produced no skill (no .claude/skills/*/SKILL.md in its dir or HOME): %s", Tail(out))
		}
		return found, nil
	case config.SkillSourceGit:
		if slices.Contains(strings.Split(filepath.ToSlash(src.Path), "/"), "..") {
			return nil, fmt.Errorf("path %q must be relative, without ..", src.Path)
		}
		ref := src.Ref
		if ref == "" {
			ref = "main"
		}
		env := map[string]string{"GIT_TERMINAL_PROMPT": "0", "DROVER_SKILL_URL": src.URL, "DROVER_SKILL_REF": ref}
		if _, err := runCmd(ctx, run, cwd,
			`git clone --quiet --depth 1 --branch "$DROVER_SKILL_REF" -- "$DROVER_SKILL_URL" repo`, env, timeout); err != nil {
			return nil, err
		}
		repo := filepath.Join(cwd, "repo")
		// Resolve the repo itself too: the temp dir may sit behind a
		// symlink (/var -> /private/var on macOS).
		if r, err := filepath.EvalSymlinks(repo); err == nil {
			repo = r
		}
		p := path.Clean("/" + filepath.ToSlash(src.Path))[1:]
		target := filepath.Join(repo, filepath.FromSlash(p))
		if real, err := filepath.EvalSymlinks(target); err != nil {
			return nil, fmt.Errorf("path %q not found in the repository", src.Path)
		} else if !within(repo, real) {
			return nil, fmt.Errorf("path %q leaves the repository", src.Path)
		} else if fi, err := os.Lstat(target); err != nil || !fi.IsDir() {
			return nil, fmt.Errorf("path %q is not a directory", src.Path)
		}
		if isFile(filepath.Join(target, "SKILL.md")) {
			name := filepath.Base(target)
			if p == "" {
				name = repoName(src.URL)
			}
			if !NameRe.MatchString(name) {
				return nil, fmt.Errorf("skill dir name %q invalid (lowercase letters, digits and -, up to 64)", name)
			}
			if err := checkSkillMD(name, target); err != nil {
				return nil, err
			}
			return []Skill{{Name: name, Dir: target}}, nil
		}
		found, err := collectDir(tmp, target)
		if err != nil {
			return nil, err
		}
		if len(found) == 0 {
			return nil, fmt.Errorf("no SKILL.md in %q nor in its subdirectories", p)
		}
		return found, nil
	}
	return nil, fmt.Errorf("unknown source type %q", src.Type)
}

func runCmd(ctx context.Context, run Runner, dir, script string, env map[string]string, timeout time.Duration) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := run(cctx, dir, script, env, timeout)
	if err == nil && cctx.Err() != nil {
		err = cctx.Err()
	}
	if err == nil {
		return out, nil
	}
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	if errors.Is(cctx.Err(), context.DeadlineExceeded) {
		return out, fmt.Errorf("timed out after %s: %s", timeout, Tail(out))
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		hint := ""
		if ee.ExitCode() == 127 || strings.Contains(out, "command not found") {
			hint = " (a program is missing on this worker: install it with host_setup)"
		}
		return out, fmt.Errorf("exit %d%s: %s", ee.ExitCode(), hint, Tail(out))
	}
	return out, fmt.Errorf("%v: %s", err, Tail(out))
}

// collectDir returns the subdirs of base holding a SKILL.md. A subdir that
// is a symlink counts only when it points inside tmp (tools that install a
// canonical copy and link it); symlinks inside a skill are never followed.
func collectDir(tmp, base string) ([]Skill, error) {
	ents, err := os.ReadDir(base)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		return nil, err
	}
	var out []Skill
	for _, e := range ents {
		n := e.Name()
		if strings.HasPrefix(n, ".") {
			continue
		}
		dir := filepath.Join(base, n)
		if e.Type()&fs.ModeSymlink != 0 {
			real, err := filepath.EvalSymlinks(dir)
			if err != nil || !within(realTmp, real) {
				continue
			}
			dir = real
		}
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() || !isFile(filepath.Join(dir, "SKILL.md")) {
			continue
		}
		if !NameRe.MatchString(n) {
			return nil, fmt.Errorf("skill dir name %q invalid (lowercase letters, digits and -, up to 64)", n)
		}
		if err := checkSkillMD(n, dir); err != nil {
			return nil, err
		}
		out = append(out, Skill{Name: n, Dir: dir})
	}
	return out, nil
}

// checkSkillMD requires the frontmatter name and description Claude Code
// needs to list the skill.
func checkSkillMD(name, dir string) error {
	b, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
	if err != nil {
		return fmt.Errorf("skill %s: %w", name, err)
	}
	fm, ok := Frontmatter(string(b))
	if !ok {
		return fmt.Errorf("skill %s: SKILL.md has no frontmatter (--- name/description ---)", name)
	}
	if s, _ := fm["name"].(string); strings.TrimSpace(s) == "" {
		return fmt.Errorf("skill %s: SKILL.md frontmatter has no name", name)
	}
	if s, _ := fm["description"].(string); strings.TrimSpace(s) == "" {
		return fmt.Errorf("skill %s: SKILL.md frontmatter has no description", name)
	}
	return nil
}

// Frontmatter parses the YAML block between the leading --- lines.
func Frontmatter(s string) (map[string]any, bool) {
	s = strings.TrimPrefix(strings.ReplaceAll(s, "\r\n", "\n"), "\ufeff")
	if !strings.HasPrefix(s, "---\n") {
		return nil, false
	}
	rest := s[4:]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return nil, false
	}
	var m map[string]any
	if yaml.Unmarshal([]byte(rest[:end]), &m) != nil || m == nil {
		return nil, false
	}
	return m, true
}

// CopyTree copies the regular files and dirs of src into dst (created),
// skipping symlinks, other special files and .git dirs. budget, when not
// nil, is decremented by each file's size; going below 0 fails.
func CopyTree(src, dst string, budget *int64) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			if d.Name() == ".git" && p != src {
				return filepath.SkipDir
			}
			return os.MkdirAll(to, 0o700)
		case !d.Type().IsRegular():
			return nil // symlinks and special files are never copied
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if budget != nil {
			if *budget -= fi.Size(); *budget < 0 {
				return fmt.Errorf("skills larger than %d MB", MaxBytes>>20)
			}
		}
		return copyFile(p, to, fi.Mode().Perm()|0o600)
	})
}

func copyFile(from, to string, mode fs.FileMode) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// Tail is the end of a command output for error messages.
func Tail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 1500 {
		s = "…" + s[len(s)-1500:]
	}
	return s
}

func isFile(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode().IsRegular()
}

func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func repoName(u string) string {
	u = strings.TrimSuffix(strings.TrimSuffix(u, "/"), ".git")
	if i := strings.LastIndexAny(u, "/:"); i >= 0 {
		u = u[i+1:]
	}
	return strings.ToLower(u)
}

// removeAll also removes read-only trees (tool caches mark files 0444).
func removeAll(dir string) {
	if os.RemoveAll(dir) == nil {
		return
	}
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			os.Chmod(p, 0o700)
		}
		return nil
	})
	os.RemoveAll(dir)
}
