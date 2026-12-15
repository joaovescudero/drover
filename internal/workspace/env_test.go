package workspace

import (
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/secrets"
)

// newTestEnv builds a project env from scratch inside t.TempDir(): its own
// GIT_CONFIG_GLOBAL (author identity, defaultBranch=main, no credential
// helper), GIT_CONFIG_NOSYSTEM=1 and GIT_TERMINAL_PROMPT=0, so the host's
// git configuration never leaks into the tests.
func newTestEnv(t *testing.T) *Env {
	t.Helper()
	dir := t.TempDir()
	l := NewLayout(dir, "p")
	p := &config.Project{ID: "p"}
	p.Git.AuthorName = "Test Author"
	p.Git.AuthorEmail = "test@example.invalid"
	p.Isolation.Home = "project"
	if err := l.Ensure(p); err != nil {
		t.Fatalf("Layout.Ensure: %v", err)
	}
	e, err := NewEnv(p, l, secrets.NewStatic("p", nil))
	if err != nil {
		t.Fatalf("NewEnv: %v", err)
	}
	return e
}

func TestNewEnvIsolation(t *testing.T) {
	e := newTestEnv(t)
	for k, want := range map[string]string{
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_TERMINAL_PROMPT": "0",
		"DROVER_PROJECT":      "p",
	} {
		if got := e.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	gc := e.Get("GIT_CONFIG_GLOBAL")
	if gc == "" || filepath.Base(gc) != "gitconfig" {
		t.Errorf("GIT_CONFIG_GLOBAL = %q, want the project gitconfig", gc)
	}
	if home := e.Get("HOME"); filepath.Base(home) != "home" {
		t.Errorf("HOME = %q, want the project home dir", home)
	}
}

func TestEnvCloneIsIndependent(t *testing.T) {
	e := &Env{vars: map[string]string{"A": "1", "B": "2"}}
	before := e.List()

	c := e.Clone()
	c.Set("X", "y")
	c.Set("A", "changed")
	c.Unset("B")

	if got := e.Get("A"); got != "1" {
		t.Errorf("original A = %q, want 1", got)
	}
	if got := e.Get("B"); got != "2" {
		t.Errorf("original B = %q, want 2", got)
	}
	if got := e.Get("X"); got != "" {
		t.Errorf("original X = %q, want empty", got)
	}
	if after := e.List(); !reflect.DeepEqual(after, before) {
		t.Errorf("original List changed: %v -> %v", before, after)
	}

	if want := []string{"A=changed", "X=y"}; !reflect.DeepEqual(c.List(), want) {
		t.Errorf("clone List = %v, want %v", c.List(), want)
	}

	// Mutating the original must not affect the clone either.
	e.Set("Z", "z")
	if got := c.Get("Z"); got != "" {
		t.Errorf("clone Z = %q, want empty", got)
	}
}

func TestEnvSetUnsetChain(t *testing.T) {
	e := &Env{vars: map[string]string{}}
	if got := e.Set("K", "v"); got != e {
		t.Fatal("Set should return the receiver")
	}
	if got := e.Unset("K"); got != e {
		t.Fatal("Unset should return the receiver")
	}
	if got := e.Get("K"); got != "" {
		t.Errorf("K = %q after Unset, want empty", got)
	}
}

func TestEnvListSorted(t *testing.T) {
	e := &Env{vars: map[string]string{"ZED": "1", "ALPHA": "a=b", "MID": ""}}
	got := e.List()
	want := []string{"ALPHA=a=b", "MID=", "ZED=1"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("List = %v, want %v", got, want)
	}
	if !sort.StringsAreSorted(got) {
		t.Errorf("List not sorted: %v", got)
	}
}

func TestNewGitDoesNotLeakCredentials(t *testing.T) {
	e := newTestEnv(t)
	before := e.List()

	g, err := NewGit(t.TempDir(), e, "user", "pass")
	if err != nil {
		t.Fatalf("NewGit: %v", err)
	}

	askpassVars := []string{"GIT_ASKPASS", AskpassUserVar, AskpassPassVar, "DROVER_ASKPASS"}
	for _, kv := range e.List() {
		for _, k := range askpassVars {
			if strings.HasPrefix(kv, k+"=") {
				t.Errorf("project env leaked %s", kv)
			}
		}
	}
	if after := e.List(); len(after) != len(before) {
		t.Errorf("project env changed by NewGit: %d -> %d entries", len(before), len(after))
	}

	for k, want := range map[string]string{
		AskpassUserVar:   "user",
		AskpassPassVar:   "pass",
		"DROVER_ASKPASS": "1",
	} {
		if got := g.env.Get(k); got != want {
			t.Errorf("git env %s = %q, want %q", k, got, want)
		}
	}
	if g.env.Get("GIT_ASKPASS") == "" {
		t.Error("git env has no GIT_ASKPASS")
	}
	// The git env still carries the project env.
	if got, want := g.env.Get("GIT_CONFIG_GLOBAL"), e.Get("GIT_CONFIG_GLOBAL"); got != want {
		t.Errorf("git env GIT_CONFIG_GLOBAL = %q, want %q", got, want)
	}
}

// "NAME?" in secret_env is exported when the host's secrets file has it and
// skipped otherwise; a plain name that is missing still fails.
func TestNewEnvOptionalSecretEnv(t *testing.T) {
	l := NewLayout(t.TempDir(), "p")
	p := &config.Project{ID: "p", SecretEnv: []string{"HAVE", "HAVE_OPT?", "MISSING_OPT?"}}
	sec := secrets.NewStatic("p", map[string]string{"HAVE": "a", "HAVE_OPT": "b"})
	e, err := NewEnv(p, l, sec)
	if err != nil {
		t.Fatalf("NewEnv: %v", err)
	}
	if e.Get("HAVE") != "a" || e.Get("HAVE_OPT") != "b" {
		t.Errorf("HAVE=%q HAVE_OPT=%q", e.Get("HAVE"), e.Get("HAVE_OPT"))
	}
	for _, kv := range e.List() {
		if strings.HasPrefix(kv, "MISSING_OPT") {
			t.Errorf("missing optional secret exported: %q", kv)
		}
	}
	p.SecretEnv = []string{"MISSING"}
	if _, err := NewEnv(p, l, sec); err == nil || !strings.Contains(err.Error(), `secret_env "MISSING" not in project secrets file`) {
		t.Errorf("err = %v", err)
	}
}
