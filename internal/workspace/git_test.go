package workspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type gitFixture struct {
	t      *testing.T
	ctx    context.Context
	env    *Env
	tmp    string
	origin string
}

func newGitFixture(t *testing.T) *gitFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	f := &gitFixture{t: t, ctx: context.Background(), env: newTestEnv(t), tmp: t.TempDir()}
	f.origin = filepath.Join(f.tmp, "origin.git")
	f.git(f.tmp).must("init", "--bare", "-b", "main", f.origin)

	seed := f.clone("seed")
	writeFile(t, filepath.Join(seed.Dir, "README"), "hello\n")
	f.wrap(seed).must("add", "README")
	f.wrap(seed).must("commit", "-m", "seed")
	f.wrap(seed).must("push", "origin", "HEAD:refs/heads/main")
	return f
}

type testGit struct {
	*Git
	f *gitFixture
}

func (f *gitFixture) wrap(g *Git) testGit { return testGit{Git: g, f: f} }

func (f *gitFixture) git(dir string) testGit {
	f.t.Helper()
	g, err := NewGit(dir, f.env, "u", "p")
	if err != nil {
		f.t.Fatalf("NewGit: %v", err)
	}
	return f.wrap(g)
}

func (g testGit) must(args ...string) string {
	g.f.t.Helper()
	out, err := g.Run(g.f.ctx, args...)
	if err != nil {
		g.f.t.Fatalf("%v", err)
	}
	return out
}

func (f *gitFixture) clone(name string) *Git {
	f.t.Helper()
	g := f.git(filepath.Join(f.tmp, name, "repo"))
	if err := g.EnsureClone(f.ctx, f.origin); err != nil {
		f.t.Fatalf("EnsureClone(%s): %v", name, err)
	}
	return g.Git
}

func (f *gitFixture) commit(g *Git, file, content string) string {
	f.t.Helper()
	writeFile(f.t, filepath.Join(g.Dir, file), content)
	f.wrap(g).must("add", file)
	f.wrap(g).must("commit", "-m", "update "+file)
	return f.wrap(g).must("rev-parse", "HEAD")
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureCloneThenFetch(t *testing.T) {
	f := newGitFixture(t)
	work := f.clone("work")
	w := f.wrap(work)

	if _, err := os.Stat(filepath.Join(work.Dir, ".git")); err != nil {
		t.Fatalf(".git missing after clone: %v", err)
	}
	mainSHA := w.must("rev-parse", "origin/main")

	other := f.clone("other")
	newMain := f.commit(other, "a.txt", "a\n")
	f.wrap(other).must("push", "origin", "HEAD:refs/heads/main")
	f.wrap(other).must("checkout", "-b", "feature")
	feature := f.commit(other, "b.txt", "b\n")
	f.wrap(other).must("push", "origin", "HEAD:refs/heads/feature")

	if got := w.must("rev-parse", "origin/main"); got != mainSHA {
		t.Fatalf("origin/main moved before fetch: %s", got)
	}

	if err := work.EnsureClone(f.ctx, f.origin); err != nil {
		t.Fatalf("second EnsureClone: %v", err)
	}
	if got := w.must("rev-parse", "origin/main"); got != newMain {
		t.Errorf("origin/main = %s, want %s", got, newMain)
	}
	if got := w.must("rev-parse", "origin/feature"); got != feature {
		t.Errorf("origin/feature = %s, want %s", got, feature)
	}
}

func TestCheckoutBranch(t *testing.T) {
	t.Run("new branch starts at origin/base", func(t *testing.T) {
		f := newGitFixture(t)
		work := f.clone("work")
		w := f.wrap(work)
		if err := work.CheckoutBranch(f.ctx, "auto/new", "main"); err != nil {
			t.Fatalf("CheckoutBranch: %v", err)
		}
		head, err := work.HeadSHA(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if want := w.must("rev-parse", "origin/main"); head != want {
			t.Errorf("HEAD = %s, want origin/main %s", head, want)
		}
		if got := w.must("rev-parse", "--abbrev-ref", "HEAD"); got != "auto/new" {
			t.Errorf("current branch = %q, want auto/new", got)
		}
	})

	t.Run("remote branch is resumed at its tip", func(t *testing.T) {
		f := newGitFixture(t)
		work := f.clone("work")
		w := f.wrap(work)

		other := f.clone("other")
		f.wrap(other).must("checkout", "-b", "auto/resume")
		f.commit(other, "a.txt", "a\n")
		tip := f.commit(other, "b.txt", "b\n")
		f.wrap(other).must("push", "origin", "HEAD:refs/heads/auto/resume")

		if err := work.EnsureClone(f.ctx, f.origin); err != nil {
			t.Fatalf("EnsureClone (fetch): %v", err)
		}
		if err := work.CheckoutBranch(f.ctx, "auto/resume", "main"); err != nil {
			t.Fatalf("CheckoutBranch: %v", err)
		}
		if head, _ := work.HeadSHA(f.ctx); head != tip {
			t.Errorf("HEAD = %s, want remote tip %s", head, tip)
		}
		if got := w.must("rev-parse", "--abbrev-ref", "HEAD"); got != "auto/resume" {
			t.Errorf("current branch = %q, want auto/resume", got)
		}
	})

	t.Run("local-only branch keeps its commits", func(t *testing.T) {
		f := newGitFixture(t)
		work := f.clone("work")
		w := f.wrap(work)

		w.must("checkout", "-b", "auto/local")
		local := f.commit(work, "local.txt", "local\n")
		w.must("checkout", "main")

		if err := work.CheckoutBranch(f.ctx, "auto/local", "main"); err != nil {
			t.Fatalf("CheckoutBranch: %v", err)
		}
		if head, _ := work.HeadSHA(f.ctx); head != local {
			t.Errorf("HEAD = %s, want local commit %s (not reset to base)", head, local)
		}
		if got := w.must("rev-parse", "--abbrev-ref", "HEAD"); got != "auto/local" {
			t.Errorf("current branch = %q, want auto/local", got)
		}
	})

	t.Run("remote wins over local branch", func(t *testing.T) {
		f := newGitFixture(t)
		work := f.clone("work")
		w := f.wrap(work)

		other := f.clone("other")
		f.wrap(other).must("checkout", "-b", "auto/both")
		remote := f.commit(other, "r.txt", "remote\n")
		f.wrap(other).must("push", "origin", "HEAD:refs/heads/auto/both")

		w.must("checkout", "-b", "auto/both")
		f.commit(work, "l.txt", "local\n")
		w.must("checkout", "main")

		if err := work.EnsureClone(f.ctx, f.origin); err != nil {
			t.Fatalf("EnsureClone (fetch): %v", err)
		}
		if err := work.CheckoutBranch(f.ctx, "auto/both", "main"); err != nil {
			t.Fatalf("CheckoutBranch: %v", err)
		}
		if head, _ := work.HeadSHA(f.ctx); head != remote {
			t.Errorf("HEAD = %s, want remote tip %s", head, remote)
		}
	})
}

func TestUnpushed(t *testing.T) {
	f := newGitFixture(t)
	work := f.clone("work")
	const branch, base = "auto/unpushed", "main"

	unpushed := func(want int, when string) {
		t.Helper()
		n, err := work.Unpushed(f.ctx, branch, base)
		if err != nil {
			t.Fatalf("Unpushed (%s): %v", when, err)
		}
		if n != want {
			t.Errorf("Unpushed (%s) = %d, want %d", when, n, want)
		}
	}

	if err := work.CheckoutBranch(f.ctx, branch, base); err != nil {
		t.Fatalf("CheckoutBranch: %v", err)
	}
	unpushed(0, "fresh branch, never pushed")

	f.commit(work, "1.txt", "1\n")
	f.commit(work, "2.txt", "2\n")
	f.commit(work, "3.txt", "3\n")
	unpushed(3, "3 local commits, never pushed")

	if err := work.PushBranch(f.ctx, branch, false); err != nil {
		t.Fatalf("PushBranch: %v", err)
	}
	unpushed(0, "after push")

	f.commit(work, "4.txt", "4\n")
	unpushed(1, "one commit after push")
}

func TestPushBranch(t *testing.T) {
	f := newGitFixture(t)
	work := f.clone("work")
	w := f.wrap(work)
	const branch = "auto/push"

	if err := work.CheckoutBranch(f.ctx, branch, "main"); err != nil {
		t.Fatalf("CheckoutBranch: %v", err)
	}
	head := f.commit(work, "1.txt", "1\n")
	if err := work.PushBranch(f.ctx, branch, false); err != nil {
		t.Fatalf("PushBranch: %v", err)
	}
	if got := w.must("ls-remote", "origin", "refs/heads/"+branch); !strings.HasPrefix(got, head) {
		t.Errorf("ls-remote = %q, want %s", got, head)
	}
	if got := w.must("rev-parse", "--abbrev-ref", "@{u}"); got != "origin/"+branch {
		t.Errorf("upstream = %q, want origin/%s", got, branch)
	}

	w.must("reset", "--hard", "HEAD~1")
	rewritten := f.commit(work, "2.txt", "2\n")
	if err := work.PushBranch(f.ctx, branch, false); err == nil {
		t.Fatal("PushBranch without force accepted a rewritten history")
	}
	if err := work.PushBranch(f.ctx, branch, true); err != nil {
		t.Fatalf("PushBranch force: %v", err)
	}
	if got := w.must("ls-remote", "origin", "refs/heads/"+branch); !strings.HasPrefix(got, rewritten) {
		t.Errorf("ls-remote after force = %q, want %s", got, rewritten)
	}
}

func TestHasChanges(t *testing.T) {
	f := newGitFixture(t)
	work := f.clone("work")

	check := func(want bool, when string) {
		t.Helper()
		got, err := work.HasChanges(f.ctx)
		if err != nil {
			t.Fatalf("HasChanges (%s): %v", when, err)
		}
		if got != want {
			t.Errorf("HasChanges (%s) = %v, want %v", when, got, want)
		}
	}

	check(false, "clean checkout")

	writeFile(t, filepath.Join(work.Dir, "README"), "modified\n")
	check(true, "modified tracked file")

	f.wrap(work).must("checkout", "--", "README")
	check(false, "after restoring")

	writeFile(t, filepath.Join(work.Dir, "new.txt"), "new\n")
	check(true, "untracked file")
}

func TestGitEnvUnlocalized(t *testing.T) {
	t.Setenv("LANG", "pt_BR.UTF-8")
	t.Setenv("LC_ALL", "pt_BR.UTF-8")
	env := newTestEnv(t)
	env.Set("LANGUAGE", "pt_BR:pt")
	g, err := NewGit(t.TempDir(), env, "u", "p")
	if err != nil {
		t.Fatal(err)
	}
	genv := gitProcessEnv(t, g)
	for _, k := range []string{"LC_ALL", "LANGUAGE"} {
		if v, ok := genv[k]; ok {
			t.Errorf("git env keeps %s=%s", k, v)
		}
	}
	for k, want := range map[string]string{"LC_MESSAGES": "C", "LANG": "pt_BR.UTF-8", "LC_CTYPE": "pt_BR.UTF-8"} {
		if genv[k] != want {
			t.Errorf("git env %s = %q, want %q", k, genv[k], want)
		}
	}
	if env.Get("LC_ALL") != "pt_BR.UTF-8" {
		t.Error("the project env (shell/agent steps) must keep LC_ALL")
	}
	_, err = g.Run(context.Background(), "rev-parse", "HEAD")
	if err == nil || !strings.Contains(err.Error(), "not a git repository") {
		t.Errorf("git error not in English: %v", err)
	}
}
