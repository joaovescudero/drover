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

type Layout struct {
	Root string
}

func NewLayout(dataDir, project string) Layout {
	return Layout{Root: filepath.Join(ProjectsDir(dataDir), project)}
}

func ProjectsDir(dataDir string) string { return filepath.Join(dataDir, "projects") }

func HostSkillsSrc(dataDir string) string { return filepath.Join(dataDir, "host-skills-src") }

func (l Layout) Workspaces() string { return filepath.Join(l.Root, "workspaces") }
func (l Layout) ClaudeDir() string  { return filepath.Join(l.Root, "claude") }
func (l Layout) GitConfig() string  { return filepath.Join(l.Root, "gitconfig") }
func (l Layout) Home() string       { return filepath.Join(l.Root, "home") }
func (l Layout) Tmp() string        { return filepath.Join(l.Root, "tmp") }

func (l Layout) Attachments(runID string) string { return filepath.Join(l.attachments(), runID) }
func (l Layout) attachments() string             { return filepath.Join(l.Root, "attachments") }

func (l Layout) IngestTmp(ingestID string) string { return filepath.Join(l.Tmp(), "ingest-"+ingestID) }

func (l Layout) Run(id string) string {
	return filepath.Join(l.Workspaces(), id)
}

func (l Layout) Checkout(id, repo string) string { return filepath.Join(l.Run(id), repo) }

func (l Layout) AutopilotCheckout(repo string) string {
	return filepath.Join(l.Workspaces(), "autopilot-"+repo)
}

func (l Layout) MCP() string { return filepath.Join(l.Root, "mcp") }

func (l Layout) HostSetup() string { return filepath.Join(l.Root, "host_setup") }

func (l Layout) SkillsSrc() string { return filepath.Join(l.Root, "skills-src") }

func (l Layout) Ensure(p *config.Project) error {
	for _, d := range []string{l.Root, l.Workspaces(), l.ClaudeDir(), l.Home(), l.Tmp(), l.MCP(), l.HostSetup()} {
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

var baseEnv = []string{"PATH", "LANG", "LC_ALL", "TERM", "SHELL", "USER", "LOGNAME"}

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
	if p.Isolation.Home == config.HomeProject {
		e.vars["HOME"] = l.Home()
		e.vars["PATH"] = joinPath(filepath.Join(l.Home(), "bin"), filepath.Join(l.Home(), ".local", "bin"), e.vars["PATH"])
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

func joinPath(dirs ...string) string {
	var out []string
	for _, d := range dirs {
		if d != "" {
			out = append(out, d)
		}
	}
	return strings.Join(out, string(os.PathListSeparator))
}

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

func (e *Env) List() []string {
	out := make([]string, 0, len(e.vars))
	for k, v := range e.vars {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}
