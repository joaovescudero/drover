package engine

import (
	"fmt"
	"strings"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
)

// Lint renders every template of every workflow (step `with`, `when`,
// prompt/body files, system prompt) against sample data and reports syntax
// errors, unknown functions and unknown fields on built-in objects. Errors
// caused only by step outputs that don't exist yet are ignored.
func Lint(b *config.Bundle) []string {
	var problems []string
	p := &b.Project
	for name, wf := range b.Workflows {
		e := &Engine{RunID: "lint", Bundle: b, Project: p, Workflow: wf,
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
		if sp := p.AI.SystemPrompt; sp != "" {
			if f, ok := b.Files[sp]; ok {
				check("ai.system_prompt", f)
			} else {
				check("ai.system_prompt", sp)
			}
		}
		for _, s := range wf.Steps {
			if s.When != "" {
				check(s.ID+".when", s.When)
			}
			for k, v := range s.With {
				walkStrings(v, func(t string) { check(s.ID+"."+k, t) })
			}
			for _, k := range []string{"prompt_file", "body_file"} {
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

// isStaticError reports errors that are bugs in the template itself rather
// than missing runtime data.
func isStaticError(err error) bool {
	m := err.Error()
	for _, s := range []string{"can't evaluate field", "function \"", "unexpected", "unterminated", "bad character", "undefined variable", "unclosed action"} {
		if strings.Contains(m, s) {
			return true
		}
	}
	return false
}
