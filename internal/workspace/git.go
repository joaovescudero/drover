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

const (
	AskpassUserVar = "DROVER_GIT_USER"
	AskpassPassVar = "DROVER_GIT_PASS"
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
	askpass := filepath.Join(filepath.Dir(self), "drover-askpass")
	if _, err := os.Stat(askpass); err != nil {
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
	if _, err := g.Run(ctx, "rev-parse", "--verify", "--quiet", "refs/remotes/"+ref); err != nil {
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
