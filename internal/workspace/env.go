// Package workspace manages per-project isolated directories, process
// environments and git checkouts on a worker host.
package workspace

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/secrets"
)

// Layout is the on-disk layout of one project on one worker host:
//
//	<data>/projects/<id>/workspaces/<run>/   git checkouts (one per run)
//	<data>/projects/<id>/claude/             CLAUDE_CONFIG_DIR (provider login)
//	<data>/projects/<id>/gitconfig           GIT_CONFIG_GLOBAL
//	<data>/projects/<id>/home/               $HOME when isolation.home=project
//	<data>/projects/<id>/tmp/                TMPDIR
//	<data>/projects/<id>/attachments/<run>/  images referenced by prompts
//	<data>/secrets/<id>.env                  secrets (0600), never leaves the host
type Layout struct {
	Root string // <data>/projects/<id>
}

func NewLayout(dataDir, project string) Layout {
	return Layout{Root: filepath.Join(dataDir, "projects", project)}
}

func (l Layout) Workspaces() string { return filepath.Join(l.Root, "workspaces") }
func (l Layout) ClaudeDir() string  { return filepath.Join(l.Root, "claude") }
func (l Layout) GitConfig() string  { return filepath.Join(l.Root, "gitconfig") }
func (l Layout) Home() string       { return filepath.Join(l.Root, "home") }
func (l Layout) Tmp() string        { return filepath.Join(l.Root, "tmp") }

// Attachments is where a run's pasted images are downloaded: outside the
// git checkouts, so they never show up in `git status` or commits.
func (l Layout) Attachments(runID string) string { return filepath.Join(l.Root, "attachments", runID) }
func (l Layout) Run(id string) string {
	return filepath.Join(l.Workspaces(), id)
}

// Ensure creates the project directories (0700) and its git config.
func (l Layout) Ensure(p *config.Project) error {
	for _, d := range []string{l.Root, l.Workspaces(), l.ClaudeDir(), l.Home(), l.Tmp()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	var b strings.Builder
	b.WriteString("# managed by drover — project-scoped git config\n")
	if p.Git.AuthorName != "" || p.Git.AuthorEmail != "" {
		fmt.Fprintf(&b, "[user]\n\tname = %s\n\temail = %s\n", p.Git.AuthorName, p.Git.AuthorEmail)
		if p.Git.SigningKey != "" {
			fmt.Fprintf(&b, "\tsigningkey = %s\n", p.Git.SigningKey)
		}
	}
	b.WriteString("[init]\n\tdefaultBranch = main\n[push]\n\tautoSetupRemote = true\n[credential]\n\thelper =\n")
	return os.WriteFile(l.GitConfig(), []byte(b.String()), 0o600)
}

// baseEnv are host variables every subprocess needs to function.
var baseEnv = []string{"PATH", "LANG", "LC_ALL", "TERM", "SHELL", "USER", "LOGNAME", "SSH_AUTH_SOCK"}

// Env builds a process environment from scratch for a project. Nothing from
// the worker's environment leaks unless listed in baseEnv or isolation.pass_env,
// and only this project's secrets are reachable.
type Env struct {
	vars map[string]string
}

func NewEnv(p *config.Project, l Layout, sec *secrets.Resolver) (*Env, error) {
	e := &Env{vars: map[string]string{}}
	for _, k := range append(append([]string{}, baseEnv...), p.Isolation.PassEnv...) {
		if v, ok := os.LookupEnv(k); ok {
			e.vars[k] = v
		}
	}
	if p.Isolation.Home == "project" {
		e.vars["HOME"] = l.Home()
	} else {
		e.vars["HOME"] = os.Getenv("HOME")
	}
	e.vars["TMPDIR"] = l.Tmp()
	e.vars["GIT_CONFIG_GLOBAL"] = l.GitConfig()
	e.vars["GIT_CONFIG_NOSYSTEM"] = "1"
	e.vars["GIT_TERMINAL_PROMPT"] = "0"
	e.vars["DROVER_PROJECT"] = p.ID
	for k, v := range p.Env {
		e.vars[k] = v
	}
	for _, name := range p.SecretEnv {
		// "NAME?" is optional: exported when the host's secrets file has it,
		// skipped otherwise (a key only some hosts have, like a gateway token).
		name, optional := strings.CutSuffix(name, "?")
		v, ok := sec.Get(name)
		if !ok {
			if optional {
				continue
			}
			return nil, fmt.Errorf("secret_env %q not in project secrets file", name)
		}
		e.vars[name] = v
	}
	return e, nil
}

// Clone returns a copy that can be extended for one subprocess.
func (e *Env) Clone() *Env {
	c := &Env{vars: make(map[string]string, len(e.vars))}
	for k, v := range e.vars {
		c.vars[k] = v
	}
	return c
}

func (e *Env) Set(k, v string) *Env { e.vars[k] = v; return e }
func (e *Env) Unset(k string) *Env  { delete(e.vars, k); return e }
func (e *Env) Get(k string) string  { return e.vars[k] }

// List returns KEY=VALUE pairs for exec.Cmd.Env.
func (e *Env) List() []string {
	out := make([]string, 0, len(e.vars))
	for k, v := range e.vars {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}
