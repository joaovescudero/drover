package workspace

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// AskpassEnv are the variables the askpass helper reads. The worker binary
// itself acts as GIT_ASKPASS (see cmd: `drover askpass`), so tokens are
// never written to disk, remotes or the git config.
const (
	AskpassUserVar = "DROVER_GIT_USER"
	AskpassPassVar = "DROVER_GIT_PASS"
)

// Git runs git commands inside a checkout with project-scoped env + credentials.
type Git struct {
	Dir string
	env *Env
}

// NewGit returns a git runner. user/pass are injected only into git's own env.
func NewGit(dir string, env *Env, user, pass string) (*Git, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	askpass := filepath.Join(filepath.Dir(self), "drover-askpass")
	if _, err := os.Stat(askpass); err != nil {
		// fall back to calling ourselves; main() detects askpass mode via env.
		askpass = self
	}
	e := env.Clone().
		Set("GIT_ASKPASS", askpass).
		Set(AskpassUserVar, user).
		Set(AskpassPassVar, pass).
		Set("DROVER_ASKPASS", "1")
	unlocalized(e)
	return &Git{Dir: dir, env: e}, nil
}

// unlocalized makes git (and curl under it) print its messages in English,
// so network errors are recognised whatever the host's locale. LC_ALL and
// LANGUAGE would override LC_MESSAGES, so they are dropped; the character
// set they selected moves to LC_CTYPE and LANG stays, keeping UTF-8 for the
// project's hooks (LC_ALL=C would propagate to them).
func unlocalized(e *Env) {
	if all := e.Get("LC_ALL"); all != "" && e.Get("LC_CTYPE") == "" {
		e.Set("LC_CTYPE", all)
	}
	e.Unset("LC_ALL").Unset("LANGUAGE").Set("LC_MESSAGES", "C")
}

// Run executes git and returns trimmed stdout.
func (g *Git) Run(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = g.Dir
	cmd.Env = g.env.List()
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// EnsureClone clones url into g.Dir if needed and fetches.
func (g *Git) EnsureClone(ctx context.Context, url string) error {
	if _, err := os.Stat(filepath.Join(g.Dir, ".git")); err == nil {
		_, err := g.Run(ctx, "fetch", "--prune", "origin")
		return err
	}
	if err := os.MkdirAll(filepath.Dir(g.Dir), 0o700); err != nil {
		return err
	}
	parent := &Git{Dir: filepath.Dir(g.Dir), env: g.env}
	_, err := parent.Run(ctx, "clone", "--filter=blob:none", url, filepath.Base(g.Dir))
	return err
}

// CheckoutBranch creates or resets the work branch. If the branch already
// exists on origin (resumed run), it continues from it.
func (g *Git) CheckoutBranch(ctx context.Context, branch, base string) error {
	if _, err := g.Run(ctx, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+branch); err == nil {
		_, err = g.Run(ctx, "checkout", "-B", branch, "origin/"+branch)
		return err
	}
	if _, err := g.Run(ctx, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch); err == nil {
		_, err = g.Run(ctx, "checkout", branch)
		return err
	}
	_, err := g.Run(ctx, "checkout", "-B", branch, "origin/"+base)
	return err
}

// HasChanges reports uncommitted changes.
func (g *Git) HasChanges(ctx context.Context) (bool, error) {
	out, err := g.Run(ctx, "status", "--porcelain")
	return out != "", err
}

// HeadSHA returns HEAD commit.
func (g *Git) HeadSHA(ctx context.Context) (string, error) { return g.Run(ctx, "rev-parse", "HEAD") }

// Ahead counts commits on HEAD that are not on ref.
func (g *Git) Ahead(ctx context.Context, ref string) (int, error) {
	out, err := g.Run(ctx, "rev-list", "--count", ref+"..HEAD")
	if err != nil {
		return 0, err
	}
	var n int
	fmt.Sscanf(out, "%d", &n)
	return n, nil
}

// Unpushed counts commits on HEAD not on origin/<branch> (or base when unpushed).
func (g *Git) Unpushed(ctx context.Context, branch, base string) (int, error) {
	ref := "origin/" + branch
	if _, err := g.Run(ctx, "rev-parse", "--verify", "--quiet", "refs/remotes/"+ref); err != nil {
		ref = "origin/" + base
	}
	return g.Ahead(ctx, ref)
}
