package skillsrc

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/config"
)

func bash(ctx context.Context, dir, script string, env map[string]string, _ time.Duration) (string, error) {
	cmd := exec.CommandContext(ctx, "bash", "-c", script)
	cmd.Dir = dir
	cmd.Env = os.Environ()
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &b, &b
	err := cmd.Run()
	return b.String(), err
}

func writeSkill(t *testing.T, dir, name string) {
	t.Helper()
	os.MkdirAll(filepath.Join(dir, "ref"), 0o755)
	os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: "+name+"\ndescription: >\n  does "+name+"\n---\nbody\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "ref", "notes.md"), []byte("notes"), 0o644)
}

func TestConcurrentEnsureFetchesOnce(t *testing.T) {
	root := t.TempDir()
	var n atomic.Int32
	run := func(ctx context.Context, dir, script string, env map[string]string, to time.Duration) (string, error) {
		n.Add(1)
		time.Sleep(50 * time.Millisecond)
		return bash(ctx, dir, script, env, to)
	}
	src := config.SkillSource{Type: "command", Run: `mkdir -p .claude/skills/x && printf -- '---\nname: x\ndescription: d\n---\n' > .claude/skills/x/SKILL.md`}
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if s, err := Ensure(context.Background(), root, src, run); err != nil || len(s) != 1 || s[0].Name != "x" {
				t.Errorf("skills=%v err=%v", s, err)
			}
		}()
	}
	wg.Wait()
	if n.Load() != 1 {
		t.Fatalf("fetched %d times, want 1", n.Load())
	}
}

// A partial cache (no marker) is not valid.
func TestCachedNeedsMarker(t *testing.T) {
	root := t.TempDir()
	src := config.SkillSource{Type: "command", Run: "x"}
	writeSkill(t, filepath.Join(root, Key(src), "x"), "x")
	if _, ok := Cached(root, src); ok {
		t.Fatal("cache without marker accepted")
	}
	os.WriteFile(filepath.Join(root, Key(src), markerFile), []byte(`["x"]`), 0o600)
	if s, ok := Cached(root, src); !ok || s[0].Dir != filepath.Join(root, Key(src), "x") {
		t.Fatalf("cached = %v %v", s, ok)
	}
	if Key(src) == Key(config.SkillSource{Type: "command", Run: "y"}) {
		t.Fatal("key ignores run")
	}
}

func gitRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo := t.TempDir()
	writeSkill(t, filepath.Join(repo, "skills", "one"), "one")
	writeSkill(t, filepath.Join(repo, "skills", "two"), "two")
	os.Symlink("/etc", filepath.Join(repo, "skills", "one", "link"))
	for _, c := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "x"}, {"tag", "v1"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, c...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", c, err, out)
		}
	}
	return "file://" + repo
}

func TestGitSource(t *testing.T) {
	url := gitRepo(t)
	root := t.TempDir()
	s, err := Ensure(context.Background(), root, config.SkillSource{Type: "git", URL: url, Path: "skills"}, bash)
	if err != nil || len(s) != 2 || s[0].Name != "one" || s[1].Name != "two" {
		t.Fatalf("skills=%v err=%v", s, err)
	}
	if _, err := os.Stat(filepath.Join(s[0].Dir, "ref", "notes.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(s[0].Dir, "link")); !os.IsNotExist(err) {
		t.Fatal("symlink copied")
	}
	s, err = Ensure(context.Background(), root, config.SkillSource{Type: "git", URL: url, Ref: "v1", Path: "skills/two"}, bash)
	if err != nil || len(s) != 1 || s[0].Name != "two" {
		t.Fatalf("single: skills=%v err=%v", s, err)
	}
	for _, c := range []struct {
		src  config.SkillSource
		want string
	}{
		{config.SkillSource{Type: "git", URL: url, Path: "nope"}, "not found"},
		{config.SkillSource{Type: "git", URL: url, Path: "../x"}, "without .."},
		{config.SkillSource{Type: "git", URL: url, Ref: "missing"}, "exit 128"},
	} {
		if _, err := Ensure(context.Background(), root, c.src, bash); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%+v: err=%v, want %q", c.src, err, c.want)
		}
	}
}

func TestSizeLimitAndSymlinkedSkillDir(t *testing.T) {
	root := t.TempDir()
	big := config.SkillSource{Type: "command", Run: `mkdir -p .claude/skills/x && printf -- '---\nname: x\ndescription: d\n---\n' > .claude/skills/x/SKILL.md && head -c 21000000 /dev/zero > .claude/skills/x/big`}
	if _, err := Ensure(context.Background(), root, big, bash); err == nil || !strings.Contains(err.Error(), "larger than 20 MB") {
		t.Fatalf("err = %v", err)
	}
	// A canonical copy linked from .claude/skills (inside the temp dir) counts.
	linked := config.SkillSource{Type: "command", Run: `mkdir -p .agents/skills/y .claude/skills && printf -- '---\nname: y\ndescription: d\n---\n' > .agents/skills/y/SKILL.md && ln -s ../../.agents/skills/y .claude/skills/y && ln -s /etc .claude/skills/etc`}
	s, err := Ensure(context.Background(), root, linked, bash)
	if err != nil || len(s) != 1 || s[0].Name != "y" {
		t.Fatalf("skills=%v err=%v", s, err)
	}
}

func TestPrune(t *testing.T) {
	root := t.TempDir()
	keep, drop := config.SkillSource{Type: "command", Run: "a"}, config.SkillSource{Type: "command", Run: "b"}
	for _, s := range []config.SkillSource{keep, drop} {
		d := filepath.Join(root, Key(s))
		writeSkill(t, filepath.Join(d, "x"), "x")
		os.WriteFile(filepath.Join(d, markerFile), []byte(`["x"]`), 0o600)
		old := time.Now().Add(-2 * time.Hour)
		os.Chtimes(filepath.Join(d, markerFile), old, old)
	}
	Prune(root, map[string]bool{Key(keep): true}, time.Hour)
	if _, ok := Cached(root, keep); !ok {
		t.Fatal("kept entry pruned")
	}
	if _, err := os.Stat(filepath.Join(root, Key(drop))); !os.IsNotExist(err) {
		t.Fatal("stale entry not pruned")
	}
}
