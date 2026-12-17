package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type Git struct {
	Dir string
	env *Env
}

func NewGit(dir string, env *Env, user, pass string) (*Git, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	e := env.Clone()
	for k, v := range AskpassEnv(self, user, pass) {
		e.Set(k, v)
	}
	unlocalized(e)
	return &Git{Dir: dir, env: e}, nil
}

type Remote interface {
	CloneURL() string
	GitCredentials() (user, pass string)
}

func Clone(ctx context.Context, dir string, env *Env, r Remote) (*Git, error) {
	user, pass := r.GitCredentials()
	g, err := NewGit(dir, env, user, pass)
	if err != nil {
		return nil, err
	}
	return g, g.EnsureClone(ctx, r.CloneURL())
}

func RepoDir(checkout, subdir string) string {
	if subdir == "" {
		return checkout
	}
	return filepath.Join(checkout, subdir)
}

func unlocalized(e *Env) {
	if all := e.Get("LC_ALL"); all != "" && e.Get("LC_CTYPE") == "" {
		e.Set("LC_CTYPE", all)
	}
	e.Unset("LC_ALL").Unset("LANGUAGE").Set("LC_MESSAGES", "C")
}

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

func (g *Git) CheckoutBranch(ctx context.Context, branch, base string) error {
	if g.OnOrigin(ctx, branch) {
		_, err := g.Run(ctx, "checkout", "-B", branch, "origin/"+branch)
		return err
	}
	if _, err := g.Run(ctx, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch); err == nil {
		_, err = g.Run(ctx, "checkout", branch)
		return err
	}
	_, err := g.Run(ctx, "checkout", "-B", branch, "origin/"+base)
	return err
}

func (g *Git) HasChanges(ctx context.Context) (bool, error) {
	out, err := g.Run(ctx, "status", "--porcelain")
	return out != "", err
}

func (g *Git) HeadSHA(ctx context.Context) (string, error) { return g.Run(ctx, "rev-parse", "HEAD") }

func (g *Git) Ahead(ctx context.Context, ref string) (int, error) {
	out, err := g.Run(ctx, "rev-list", "--count", ref+"..HEAD")
	if err != nil {
		return 0, err
	}
	var n int
	fmt.Sscanf(out, "%d", &n)
	return n, nil
}

func (g *Git) Unpushed(ctx context.Context, branch, base string) (int, error) {
	ref := "origin/" + branch
	if !g.OnOrigin(ctx, branch) {
		ref = "origin/" + base
	}
	return g.Ahead(ctx, ref)
}

func (g *Git) PushBranch(ctx context.Context, branch string, force bool) error {
	args := []string{"push", "-u", "origin", "HEAD:refs/heads/" + branch}
	if force {
		args = append(args, "--force-with-lease")
	}
	_, err := g.Run(ctx, args...)
	return err
}

func (g *Git) ForcePushBranch(ctx context.Context, branch, expected string) error {
	lease := "--force-with-lease=refs/heads/" + branch + ":" + expected
	_, err := g.Run(ctx, "push", lease, "origin", "HEAD:refs/heads/"+branch)
	return err
}

func (g *Git) ReadOnlyCheckout(ctx context.Context, ref string) error {
	for _, args := range [][]string{
		{"checkout", "--force", "--detach", ref},
		{"reset", "--hard", ref},
		{"clean", "-ffd"},
		{"config", "remote.origin.pushurl", "autopilot-is-read-only://push-disabled"},
	} {
		if _, err := g.Run(ctx, args...); err != nil {
			return err
		}
	}
	return nil
}

func (g *Git) OnOrigin(ctx context.Context, branch string) bool {
	_, err := g.Run(ctx, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+branch)
	return err == nil
}

func (g *Git) RemoteBranchSHA(ctx context.Context, branch string) (string, error) {
	out, err := g.Run(ctx, "ls-remote", "--exit-code", "--heads", "origin", "refs/heads/"+branch)
	if ee := (*exec.ExitError)(nil); errors.As(err, &ee) && ee.ExitCode() == 2 {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if f := strings.Fields(out); len(f) > 0 {
		return f[0], nil
	}
	return "", nil
}

const (
	OpMerge      = "merge"
	OpRebase     = "rebase"
	OpCherryPick = "cherry-pick"
)

var opMarkers = map[string][]string{
	OpMerge:      {"MERGE_HEAD"},
	OpRebase:     {"rebase-merge", "rebase-apply"},
	OpCherryPick: {"CHERRY_PICK_HEAD"},
}

func (g *Git) InProgress(ctx context.Context, op string) bool {
	for _, m := range opMarkers[op] {
		p, err := g.Run(ctx, "rev-parse", "--git-path", m)
		if err != nil {
			continue
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(g.Dir, p)
		}
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

func (g *Git) Abort(ctx context.Context, op string) error {
	_, err := g.Run(ctx, op, "--abort")
	return err
}

func (g *Git) ConflictedFiles(ctx context.Context) ([]string, error) {
	out, err := g.Run(ctx, "diff", "--name-only", "--diff-filter=U")
	if err != nil || out == "" {
		return nil, err
	}
	return strings.Split(out, "\n"), nil
}

func (g *Git) MergeOrigin(ctx context.Context, base string) (merged bool, conflicts []string, err error) {
	if _, err := g.Run(ctx, "fetch", "origin", base); err != nil {
		return false, nil, err
	}
	ref := "origin/" + base
	if _, err := g.Run(ctx, "merge-base", "--is-ancestor", ref, "HEAD"); err == nil {
		return false, nil, nil
	}
	_, mergeErr := g.Run(ctx, "merge", "--no-edit", "--no-ff", ref)
	if mergeErr == nil {
		return true, nil, nil
	}
	files, err := g.ConflictedFiles(ctx)
	if err == nil && len(files) > 0 {
		return true, files, nil
	}
	return false, nil, errors.Join(mergeErr, err, g.Abort(ctx, OpMerge))
}

func (g *Git) UnresolvedConflicts(ctx context.Context) ([]string, error) {
	if !g.InProgress(ctx, OpMerge) {
		return nil, nil
	}
	out, _ := g.Run(ctx, "diff", "--cached", "--check", "HEAD")
	var bad []string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "leftover conflict marker") {
			bad = append(bad, strings.TrimSuffix(strings.TrimSpace(l), ": leftover conflict marker"))
		}
	}
	files, err := g.ConflictedFiles(ctx)
	return append(bad, files...), err
}
