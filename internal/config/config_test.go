package config

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestWorkflowStepNameOptional(t *testing.T) {
	raw := `steps:
  - id: refine
    name: "Refine task"
    type: log
  - id: blank
    name: "   "
    type: log
  - id: plain
    type: log
`
	var wf Workflow
	if err := strictUnmarshal([]byte(raw), &wf); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if err := wf.Validate(nil); err != nil {
		t.Fatalf("validate: %v", err)
	}
	steps := wf.Steps
	want := map[string]string{"refine": "Refine task", "blank": "", "plain": ""}
	for _, s := range steps {
		if s.Name != want[s.ID] {
			t.Errorf("step %s: name = %q, want %q", s.ID, s.Name, want[s.ID])
		}
	}
}

func TestIngestReviewSpecConfig(t *testing.T) {
	project := func(ingest string) string {
		return `id: demo
tracker: {type: github_issues, owner: o, repo: r, token: secret:T}
ingest: ` + ingest + `
repos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]
`
	}
	withRefine := "steps:\n  - {id: refine, type: log}\n  - {id: spec, type: task.update}\n"
	noRefine := "steps:\n  - {id: implement, type: log}\n"

	b, err := BundleFromFiles(map[string]string{"project.yaml": project("{enabled: true}"), "workflow.yaml": withRefine})
	if err != nil {
		t.Fatal(err)
	}
	if !b.Project.Ingest.ReviewSpecEnabled() || b.Project.Ingest.RefineStep != "refine" {
		t.Fatalf("defaults: %+v", b.Project.Ingest)
	}

	_, err = BundleFromFiles(map[string]string{"project.yaml": project("{enabled: true}"), "workflow.yaml": noRefine})
	if err == nil || !strings.Contains(err.Error(), `ingest.refine_step "refine" not found`) {
		t.Fatalf("missing refine step: %v", err)
	}
	_, err = BundleFromFiles(map[string]string{"project.yaml": project("{enabled: true, refine_step: plan}"), "workflow.yaml": withRefine})
	if err == nil || !strings.Contains(err.Error(), `ingest.refine_step "plan" not found`) {
		t.Fatalf("custom missing refine step: %v", err)
	}
	b, err = BundleFromFiles(map[string]string{"project.yaml": project("{enabled: true, review_spec: false}"), "workflow.yaml": noRefine})
	if err != nil || b.Project.Ingest.ReviewSpecEnabled() {
		t.Fatalf("review_spec false: %v %+v", err, b.Project.Ingest)
	}
	if _, err := BundleFromFiles(map[string]string{"project.yaml": project("{enabled: false}"), "workflow.yaml": noRefine}); err != nil {
		t.Fatalf("ingest disabled: %v", err)
	}
}

func TestWithJumpsValidated(t *testing.T) {
	for typ, key := range withJumps {
		var wf Workflow
		raw := "steps:\n  - {id: refine, type: log}\n  - {id: gate, type: " + typ + ", with: {" + key + ": nope}}\n"
		if err := strictUnmarshal([]byte(raw), &wf); err != nil {
			t.Fatal(err)
		}
		if err := wf.Validate(nil); err == nil || !strings.Contains(err.Error(), key+` unknown step "nope"`) {
			t.Fatalf("%s: validate: %v", typ, err)
		}
		wf.Steps[1].With[key] = "refine"
		if err := wf.Validate(nil); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHealthStepsAndOSValidated(t *testing.T) {
	bundle := func(health string) (*Bundle, error) {
		return BundleFromFiles(map[string]string{
			"project.yaml": `
id: demo
tracker: {type: none}
repos:
  - {name: app, type: github, owner: o, repo: r, token: secret:T}
  - {name: web, type: github, owner: o, repo: w, token: secret:T, workflow: web.workflow.yaml}
health: [` + health + `]
`,
			"workflow.yaml":     "steps: [{id: implement, type: set}]",
			"web.workflow.yaml": "steps: [{id: build, type: set}]",
		})
	}
	for _, c := range []struct{ health, want string }{
		{`{name: net, check: "true", steps: [implment]}`, `health net: unknown step "implment"`},
		{`{name: net, check: "true", steps: [implement, nope]}`, `health net: unknown step "nope"`},
		{`{name: net, check: "true", steps: [implement], os: [macos]}`, `health net: unknown os "macos" (GOOS: aix,`},
		{`{name: net, check: "true", steps: [implement], os: [Linux]}`, `health net: unknown os "Linux"`},
		{`{name: net, check: "true", steps: [implement], os: [""]}`, `health net: unknown os ""`},
		{`{name: net, check: "true", steps: [implement]}`, ""},
		{`{name: net, check: "true", steps: [build]}`, ""},
		{`{name: net, check: "true", steps: [implement, build], os: [darwin, linux]}`, ""},
		{`{name: net, check: "true", steps: [implement], os: []}`, ""},
	} {
		_, err := bundle(c.health)
		if c.want == "" {
			if err != nil {
				t.Errorf("%s: unexpected err %v", c.health, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.health, err, c.want)
		}
	}
}

func TestHostSetupValidated(t *testing.T) {
	for _, c := range []struct{ setup, want string }{
		{`{name: cli, run: "true"}`, ""},
		{`{name: cli, check: "true", run: "true", os: [linux], hosts: [w1], timeout: 10m}`, ""},
		{`{run: "true"}`, `host_setup[0]: name is required`},
		{`{name: cli, run: "true"}, {name: cli, run: "true"}`, `host_setup[1]: name is required and must be unique`},
		{`{name: cli, check: "true"}`, `host_setup cli: run is required`},
		{`{name: cli, run: "true", os: [macos]}`, `host_setup cli: unknown os "macos"`},
	} {
		_, err := BundleFromFiles(map[string]string{
			"project.yaml": `
id: demo
tracker: {type: none}
repos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]
host_setup: [` + c.setup + `]
`,
			"workflow.yaml": "steps: [{id: implement, type: set}]",
		})
		if c.want == "" {
			if err != nil {
				t.Errorf("%s: unexpected err %v", c.setup, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.setup, err, c.want)
		}
	}
}

func TestRepoAllowsBase(t *testing.T) {
	r := RepoConfig{BaseBranch: "main", BaseBranches: []string{"release/*"}}
	for b, want := range map[string]bool{
		"main": true, "release/3.0.4": true, "release/a/b": false, "develop": false,
		"": false, "-x": false, "release/..": false,
	} {
		if got := r.AllowsBase(b); got != want {
			t.Errorf("AllowsBase(%q) = %v, want %v", b, got, want)
		}
	}
}

func TestStepTypesDocumented(t *testing.T) {
	doc, err := os.ReadFile("../../docs/workflow.md")
	if err != nil {
		t.Fatal(err)
	}
	for typ := range KnownStepTypes {
		if !strings.Contains(string(doc), "`"+typ+"`") {
			t.Errorf("step type %s is not described in docs/workflow.md", typ)
		}
	}
}

func TestIsUnknownFieldErr(t *testing.T) {
	var v struct {
		A int `yaml:"a"`
	}
	unknown := strictUnmarshal([]byte("b: 1"), &v)
	typeErr := strictUnmarshal([]byte("a: nope"), &v)
	syntax := strictUnmarshal([]byte("a: ["), &v)
	for _, c := range []struct {
		err  error
		want bool
	}{
		{unknown, true},
		{fmt.Errorf("project.yaml: %w", unknown), true},
		{typeErr, false},
		{syntax, false},
		{errors.New("field b not found in type x"), false},
		{nil, false},
	} {
		if got := IsUnknownFieldErr(c.err); got != c.want {
			t.Errorf("%v: got %v", c.err, got)
		}
	}
}
