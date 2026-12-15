package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
)

// skillCmd writes skills a and b in the command's dir and g in its HOME
// (like `skills add -g`), counting its executions in count.
func skillCmd(count string) string {
	mk := func(base, name string) string {
		return `mkdir -p ` + base + `/.claude/skills/` + name + `/scripts && printf -- '---\nname: ` + name +
			`\ndescription: skill ` + name + `\n---\nbody\n' > ` + base + `/.claude/skills/` + name + `/SKILL.md && echo run > ` +
			base + `/.claude/skills/` + name + `/scripts/run.sh`
	}
	return "echo x >> " + count + " && test \"$PWD\" != \"$HOME\" && " + mk(".", "a") + " && " + mk(".", "b") + " && " + mk(`"$HOME"`, "g")
}

func TestExternalSkillsFetchedCachedAndInstalled(t *testing.T) {
	data := t.TempDir()
	count := filepath.Join(data, "count")
	realHome, _ := os.UserHomeDir()
	exec := func(skills []config.Skill) (*Engine, string) {
		t.Helper()
		e, rep, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
		e.Layout.Root = filepath.Join(data, "projects", "demo")
		e.Project.AI.Provider = "claude-code"
		e.Project.Skills = skills
		status, err := e.Execute(context.Background())
		ev := strings.Join(rep.snapshot(), "\n")
		if err != nil || status != protocol.StatusSucceeded {
			t.Fatalf("status=%s err=%v\n%s", status, err, ev)
		}
		return e, ev
	}
	src := &config.SkillSource{Type: "command", Run: skillCmd(count)}
	e, ev := exec([]config.Skill{{Name: "pack", Source: src}})
	if !strings.Contains(ev, "skill pack: ok (a, b, g)") {
		t.Fatalf("events:\n%s", ev)
	}
	skills := filepath.Join(e.Layout.ClaudeDir(), "skills")
	for _, n := range []string{"a", "b", "g"} {
		if _, err := os.Stat(filepath.Join(skills, n, "scripts", "run.sh")); err != nil {
			t.Fatalf("skill %s not installed with its files: %v", n, err)
		}
	}
	if _, err := os.Stat(filepath.Join(realHome, ".claude", "skills", "g")); err == nil {
		t.Fatal("the command wrote in the real HOME")
	}
	if ents, _ := os.ReadDir(filepath.Join(e.Layout.Root, "skills-src")); len(ents) != 1 {
		t.Fatalf("cache dirs = %v", ents)
	}

	// Cached: the command does not run again.
	exec([]config.Skill{{Name: "pack", Source: src}})
	if b, _ := os.ReadFile(count); string(b) != "x\n" {
		t.Fatalf("runs = %q, want 1", b)
	}
	// Edited entry: fetched again.
	src2 := &config.SkillSource{Type: "command", Run: skillCmd(count) + " && true"}
	exec([]config.Skill{{Name: "pack", Source: src2}})
	if b, _ := os.ReadFile(count); string(b) != "x\nx\n" {
		t.Fatalf("runs = %q, want 2", b)
	}
	// Disabled: its skills go away; an inline one with a clashing name stays
	// inline (first entry wins, warned).
	_, ev = exec([]config.Skill{{Name: "a", Description: "inline", Body: "mine"}, {Name: "pack", Source: src2}})
	if !strings.Contains(ev, "skill a from project entry pack ignored") {
		t.Fatalf("no clash warning:\n%s", ev)
	}
	if b, _ := os.ReadFile(filepath.Join(skills, "a", "SKILL.md")); !strings.Contains(string(b), "mine") {
		t.Fatalf("a = %q", b)
	}
	if _, err := os.Stat(filepath.Join(skills, "a", "scripts")); !os.IsNotExist(err) {
		t.Fatal("old external files left in the inline skill")
	}
	// Without enabled external entries the worker's agent.New syncs them.
	e, _ = exec([]config.Skill{{Name: "pack", Source: src2, Disabled: true}})
	if _, err := agent.New(e.Project, e.Layout, e.Env, e.Secrets); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"a", "b", "g"} {
		if _, err := os.Stat(filepath.Join(skills, n)); !os.IsNotExist(err) {
			t.Fatalf("skill %s still installed", n)
		}
	}
}

// Host entries are cached in the host's dir; the project's skill wins.
func TestExternalHostSkills(t *testing.T) {
	data := t.TempDir()
	e, rep, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	e.Layout.Root = filepath.Join(data, "projects", "demo")
	e.Project.AI.Provider = "claude-code"
	e.Project.Skills = []config.Skill{{Name: "a", Description: "project", Body: "project a"}}
	e.HostExtras = agent.Extras{SkillsCache: filepath.Join(data, "host-skills-src"),
		Skills: []agent.Skill{{Name: "hostpack", Source: &config.SkillSource{Type: "command", Run: skillCmd(filepath.Join(data, "count"))}}}}
	if status, err := e.Execute(context.Background()); err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.snapshot(), "\n"))
	}
	skills := filepath.Join(e.Layout.ClaudeDir(), "skills")
	if b, _ := os.ReadFile(filepath.Join(skills, "a", "SKILL.md")); !strings.Contains(string(b), "project a") {
		t.Fatalf("a = %q, want the project's", b)
	}
	if _, err := os.Stat(filepath.Join(skills, "b", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(e.HostExtras.SkillsCache); len(ents) != 1 {
		t.Fatalf("host cache = %v", ents)
	}
}

// A failed fetch without cache stops the run before its first step as a host
// environment failure, citing the entry and the output.
func TestExternalSkillFailureIsEnvironment(t *testing.T) {
	for _, c := range []struct{ run, want string }{
		{"echo offline; exit 7", "skill project pack: exit 7: offline"},
		{"echo nothing here", "produced no skill"},
		{"mkdir -p .claude/skills/x && echo hi > .claude/skills/x/SKILL.md", "no frontmatter"},
		{"mkdir -p .claude/skills/Bad && printf -- '---\\nname: b\\ndescription: d\\n---\\n' > .claude/skills/Bad/SKILL.md", `name "Bad" invalid`},
	} {
		e, _, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
		e.Project.AI.Provider = "claude-code"
		e.Project.Skills = []config.Skill{{Name: "pack", Source: &config.SkillSource{Type: "command", Run: c.run}}}
		status, err := e.Execute(context.Background())
		if status != protocol.StatusFailed || err == nil || !isEnvFailure(err) || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("status=%s err=%v, want %q", status, err, c.want)
		}
		if e.State.Vars["verified"] != nil || e.State.Cursor != "verify" {
			t.Fatalf("a step ran (cursor %q)", e.State.Cursor)
		}
	}
}
