package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/workspace"
)

// gitSource keeps a shallow checkout of one ref in <base>/git. A new commit
// is fetched outside reloadMu and applied with reset --hard + clean under it.
type gitSource struct {
	url, ref, path string
	base           string // <data_dir>/projects-source
	dir            string // <base>/git (the checkout)
	home           string // HOME of the git processes
	sshKey, known  string
	user           string
	askpass        string // this binary (GIT_ASKPASS helper mode)
	mask           func(string) string

	head   string // full sha checked out ("" = no usable checkout)
	broken bool   // the next sync clones again
	fails  int    // consecutive fetch failures of the current checkout
}

// maxFetchFails is how many fetches in a row may fail before cloning again.
const maxFetchFails = 3

// gitState is <base>/git.json: what the checkout was cloned from.
type gitState struct {
	URL string `json:"url"`
	Ref string `json:"ref"`
}

func newGitSource(c *ProjectsSourceConfig, base string) (*gitSource, error) {
	g := &gitSource{url: c.URL, ref: c.Ref, path: c.Path, base: base, dir: filepath.Join(base, "git"),
		home: filepath.Join(base, "home"), mask: func(s string) string { return s }}
	if a := c.Auth; a != nil {
		g.sshKey, g.known, g.user = a.SSHKey, a.KnownHosts, a.Username
	}
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("projects_source: %w", err)
	}
	g.askpass = self
	return g, nil
}

func (g *gitSource) kind() string { return protocol.ProjectSourceGit }

func (g *gitSource) root() string {
	if g.head == "" {
		return ""
	}
	return filepath.Join(g.dir, filepath.FromSlash(g.path))
}

func (g *gitSource) version() string {
	if len(g.head) > 12 {
		return g.head[:12]
	}
	return g.head
}

// env builds the git environment from scratch: no system/global config, no
// prompt, the token only through the askpass helper's variables.
func (g *gitSource) env(token string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + g.home,
		"LC_ALL=C",
		"GIT_CEILING_DIRECTORIES=" + g.base,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		// Symlinks are checked out as plain files with the target path:
		// a commit must never make the bundle read a server file.
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.symlinks",
		"GIT_CONFIG_VALUE_0=false",
	}
	if g.sshKey != "" {
		env = append(env, fmt.Sprintf("GIT_SSH_COMMAND=ssh -i '%s' -o IdentitiesOnly=yes -o UserKnownHostsFile='%s' -o StrictHostKeyChecking=yes -o BatchMode=yes",
			g.sshKey, g.known))
	} else {
		env = append(env, "GIT_SSH_COMMAND=ssh -o BatchMode=yes -o StrictHostKeyChecking=yes")
	}
	if token != "" {
		env = append(env, "GIT_ASKPASS="+g.askpass, "DROVER_ASKPASS=1",
			workspace.AskpassUserVar+"="+g.user, workspace.AskpassPassVar+"="+token)
	}
	return env
}

// command builds a git command (argv never carries the token).
func (g *gitSource) command(ctx context.Context, dir, token string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = g.env(token)
	// A killed git can leave ssh/remote helpers holding the output pipes:
	// don't wait for them past the timeout.
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

func (g *gitSource) run(ctx context.Context, dir, token string, args ...string) (string, error) {
	cmd := g.command(ctx, dir, token, args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("git %s: %w", args[0], ctx.Err())
		}
		msg := strings.TrimSpace(errb.String())
		if len(msg) > 1500 {
			msg = msg[len(msg)-1500:]
		}
		return "", errors.New(g.mask(fmt.Sprintf("git %s: %v: %s", args[0], err, msg)))
	}
	return strings.TrimSpace(out.String()), nil
}

func (g *gitSource) stateFile() string { return filepath.Join(g.base, "git.json") }

// load accepts the checkout left by a previous run when it was cloned from
// the same url and ref and still resolves HEAD.
func (g *gitSource) load() {
	g.head = ""
	b, err := os.ReadFile(g.stateFile())
	if err != nil {
		return
	}
	var st gitState
	if json.Unmarshal(b, &st) != nil || st.URL != g.url || st.Ref != g.ref {
		return
	}
	if _, err := os.Stat(filepath.Join(g.dir, ".git")); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), sourceApplyTimeout)
	defer cancel()
	head, err := g.run(ctx, g.dir, "", "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return
	}
	if fi, err := os.Stat(filepath.Join(g.dir, filepath.FromSlash(g.path))); err != nil || !fi.IsDir() {
		return
	}
	g.head = head
}

// usable reports whether the checkout can be fetched into (else: clone).
func (g *gitSource) usable(ctx context.Context) bool {
	if g.head == "" || g.broken {
		return false
	}
	if _, err := os.Stat(filepath.Join(g.dir, ".git")); err != nil {
		return false
	}
	_, err := g.run(ctx, g.dir, "", "rev-parse", "--verify", "HEAD^{commit}")
	return err == nil
}

// checkPath fails when the source path is not a directory in commit sha.
func (g *gitSource) checkPath(ctx context.Context, dir, sha string) error {
	if g.path == "." {
		return nil
	}
	t, err := g.run(ctx, dir, "", "cat-file", "-t", sha+":"+g.path)
	if err != nil || t != "tree" {
		return fmt.Errorf("path %q not found in %s@%s (%s)", g.path, displayURL(g.url), g.ref, shortSHA(sha))
	}
	return nil
}

func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

func (g *gitSource) fetch(ctx context.Context, token string) (func(context.Context) (bool, error), error) {
	if err := os.MkdirAll(g.home, 0o700); err != nil {
		return nil, err
	}
	if !g.usable(ctx) {
		return g.clone(ctx, token)
	}
	_, err := g.run(ctx, g.dir, token, "fetch", "--depth", "1", "--no-tags", "origin", g.ref)
	var sha string
	if err == nil {
		sha, err = g.run(ctx, g.dir, "", "rev-parse", "--verify", "FETCH_HEAD^{commit}")
	}
	if err != nil {
		// A damaged checkout can resolve HEAD and still never fetch. Cloning
		// again is safe even if the cause is elsewhere (network, auth): the
		// current checkout is only replaced by a successful clone.
		if g.fails++; g.fails >= maxFetchFails {
			g.broken = true
		}
		return nil, err
	}
	g.fails = 0
	if sha == g.head {
		return nil, nil
	}
	if err := g.checkPath(ctx, g.dir, sha); err != nil {
		return nil, err
	}
	return func(ctx context.Context) (bool, error) {
		if _, err := g.run(ctx, g.dir, "", "reset", "--hard", sha); err != nil {
			g.broken = true
			return false, err
		}
		if _, err := g.run(ctx, g.dir, "", "clean", "-fdx"); err != nil {
			g.broken = true
			return false, err
		}
		g.head = sha
		return true, nil
	}, nil
}

// clone makes a new shallow checkout in a temp dir; apply swaps it in.
func (g *gitSource) clone(ctx context.Context, token string) (func(context.Context) (bool, error), error) {
	tmp, err := os.MkdirTemp(g.base, "git-tmp-")
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(tmp)
		}
	}()
	if _, err := g.run(ctx, g.base, token, "clone", "--quiet", "--depth", "1", "--single-branch", "--no-tags", "--branch", g.ref, "--", g.url, tmp); err != nil {
		return nil, err
	}
	sha, err := g.run(ctx, tmp, "", "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return nil, err
	}
	if err := g.checkPath(ctx, tmp, sha); err != nil {
		return nil, err
	}
	ok = true
	return func(context.Context) (bool, error) {
		defer os.RemoveAll(tmp)
		old := ""
		if _, err := os.Stat(g.dir); err == nil {
			old = g.dir + ".old"
			os.RemoveAll(old)
			if err := os.Rename(g.dir, old); err != nil {
				return false, err
			}
		}
		if err := os.Rename(tmp, g.dir); err != nil {
			if old != "" {
				os.Rename(old, g.dir)
			}
			return false, err
		}
		if old != "" {
			os.RemoveAll(old)
		}
		b, _ := json.Marshal(gitState{URL: g.url, Ref: g.ref})
		if err := os.WriteFile(g.stateFile(), b, 0o600); err != nil {
			return false, err
		}
		changed := sha != g.head
		g.head, g.broken, g.fails = sha, false, 0
		return changed, nil
	}, nil
}
