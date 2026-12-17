package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
)

type LintError struct{ Problems []string }

func (e *LintError) Error() string {
	return "template problems: " + strings.Join(e.Problems, "; ")
}

func ProjectIDs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			ids = append(ids, e.Name())
		}
	}
	return ids, nil
}

func LoadProject(dir, id string) (*config.Bundle, error) {
	b, err := config.LoadBundle(os.DirFS(filepath.Join(dir, id)))
	if err != nil {
		return nil, err
	}
	return b, CheckBundle(b, id)
}

func CheckBundle(b *config.Bundle, id string) error {
	if problems := Lint(b); len(problems) > 0 {
		return &LintError{Problems: problems}
	}
	if b.Project.ID != id {
		return fmt.Errorf("project id %q must match directory name %q", b.Project.ID, id)
	}
	return nil
}

func Lint(b *config.Bundle) []string {
	var problems []string
	p := &b.Project
	for name, wf := range b.Workflows {
		e := &Engine{RunID: "lint", Bundle: b, Workflow: wf,
			State: NewState(model.Task{Key: "KEY-1", Title: "Sample", Labels: []string{"x"}}, "")}
		if len(p.Repos) > 0 {
			e.State.Repo = p.Repos[0].Name
		}
		e.State.PR = &model.PullRequest{ID: "1", Number: 1, URL: "https://example/pr/1"}
		e.State.Branch = "branch"
		data := e.data()
		check := func(where, text string) {
			if _, err := render(where, text, data); err != nil && isStaticError(err) {
				problems = append(problems, fmt.Sprintf("%s: %s", name, err))
			}
		}
		if sp := systemPrompt(b); sp != "" {
			check("ai.system_prompt", sp)
		}
		for _, s := range wf.Steps {
			if s.When != "" {
				check(s.ID+".when", s.When)
			}
			for k, v := range s.With {
				walkStrings(v, func(t string) { check(s.ID+"."+k, t) })
			}
			for _, k := range config.BundleFileKeys {
				if f, ok := s.With[k].(string); ok {
					check(s.ID+"."+k+"("+f+")", b.Files[f])
				}
			}
		}
	}
	return problems
}

func walkStrings(v any, f func(string)) {
	switch x := v.(type) {
	case string:
		f(x)
	case map[string]any:
		for _, e := range x {
			walkStrings(e, f)
		}
	case []any:
		for _, e := range x {
			walkStrings(e, f)
		}
	}
}

func isStaticError(err error) bool {
	m := err.Error()
	for _, s := range []string{"can't evaluate field", "function \"", "unexpected", "unterminated", "bad character", "undefined variable", "unclosed action"} {
		if strings.Contains(m, s) {
			return true
		}
	}
	return false
}
