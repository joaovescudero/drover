package config

import (
	"strings"
	"testing"
	"time"
)

const apBase = `
id: acme
tracker: {type: github_issues, owner: o, repo: r, token: secret:T}
repos:
  - name: app
    type: github
    owner: o
    repo: r
    token: secret:T
    commands: {test: "go test ./...", lint: "go vet ./...", cover: "go test -cover ./..."}
`

func load(t *testing.T, extra string, files map[string]string) (*Bundle, error) {
	t.Helper()
	all := map[string]string{"project.yaml": apBase + extra, "workflow.yaml": "steps: [{id: a, type: log}]"}
	for k, v := range files {
		all[k] = v
	}
	return BundleFromFiles(all)
}

func TestAutopilotAbsentIsDisabled(t *testing.T) {
	b, err := load(t, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	a := b.Project.Autopilot
	if a.Enabled || b.Project.UsesIngest() {
		t.Fatalf("autopilot should be off: %+v", a)
	}
}

func TestAutopilotDefaults(t *testing.T) {
	b, err := load(t, "autopilot: {enabled: true}\n", nil)
	if err != nil {
		t.Fatal(err)
	}
	a := b.Project.Autopilot
	if a.MaxActiveTasks != 3 || a.MaxTasksPerCycle != 3 || a.MaxTasksPerDay != 10 || a.MaxUsagePct != 80 ||
		a.BudgetUSDPerDay != 0 || a.IdleInterval.D() != 6*time.Hour || a.DedupeWindow.D() != 720*time.Hour ||
		a.Timeout.D() != 45*time.Minute || strings.Join(a.Labels, ",") != "autopilot" {
		t.Fatalf("defaults = %+v", a)
	}
	if !b.Project.UsesIngest() {
		t.Fatal("autopilot must enable the ingest pipeline")
	}
	repos := b.Project.AutopilotRepos()
	if len(repos) != 1 || strings.Join(b.Project.AutopilotCommands(repos[0]), ",") != "test,lint" {
		t.Fatalf("repos=%v commands=%v", repos, b.Project.AutopilotCommands(repos[0]))
	}
}

func TestAutopilotFullBlock(t *testing.T) {
	b, err := load(t, `
autopilot:
  enabled: true
  repos: [app]
  commands: [test, cover]
  focus: [bugs, tests]
  prompt_file: prompts/autopilot.md
  model: opus
  timeout: 10m
  labels: []
  max_active_tasks: 1
  max_tasks_per_cycle: 2
  max_tasks_per_day: 4
  max_usage_pct: 50
  budget_usd_per_day: 12.5
  idle_interval: 1h
  dedupe_window: 24h
  app:
    start: "./server"
    ready: "http://127.0.0.1:9000/healthz"
    url: "http://127.0.0.1:9000"
    e2e: ["npm run e2e"]
`, map[string]string{"prompts/autopilot.md": "{{.Repo.Name}} {{join .Focus \",\"}} {{.App.URL}}"})
	if err != nil {
		t.Fatal(err)
	}
	a := b.Project.Autopilot
	if a.MaxUsagePct != 50 || a.BudgetUSDPerDay != 12.5 || len(a.Labels) != 0 || a.App.ReadyTimeout.D() != 2*time.Minute ||
		strings.Join(b.Project.AutopilotCommands(b.Project.Repos[0]), ",") != "test,cover" {
		t.Fatalf("parsed = %+v app=%+v", a, a.App)
	}
}

func TestAutopilotValidation(t *testing.T) {
	cases := map[string]string{
		"max_active_tasks":     "autopilot: {enabled: true, max_active_tasks: -1}",
		"max_usage_pct":        "autopilot: {enabled: true, max_usage_pct: 150}",
		"budget":               "autopilot: {enabled: true, budget_usd_per_day: -2}",
		"prompt_file":          "autopilot: {enabled: true, prompt_file: prompts/missing.md}",
		"unknown repo":         "autopilot: {enabled: true, repos: [nope]}",
		"command":              "autopilot: {enabled: true, commands: [bench]}",
		"app.ready":            "autopilot: {enabled: true, app: {start: ./run}}",
		"app.ready URL":        "autopilot: {enabled: true, app: {start: ./run, ready: 'http://bad host:3000/'}}",
		"unknown field":        "autopilot: {enabled: true, max_tasks: 3}",
		"bad prompt template":  "autopilot: {enabled: true, prompt_file: prompts/bad.md}",
		"unknown prompt field": "autopilot: {enabled: true, prompt_file: prompts/field.md}",
	}
	for name, y := range cases {
		if _, err := load(t, y+"\n", map[string]string{"prompts/bad.md": "{{nope .X}}", "prompts/field.md": "{{.Repo.Nmae}}"}); err == nil {
			t.Errorf("%s: expected validation error", name)
		}
	}
	if _, err := load(t, "autopilot: {enabled: false, max_usage_pct: 500}\n", nil); err != nil {
		t.Errorf("disabled block should not fail: %v", err)
	}
	_, err := BundleFromFiles(map[string]string{"workflow.yaml": "steps: [{id: a, type: log}]", "project.yaml": `
id: x
repos: [{name: a, type: github, owner: o, repo: r, token: t}]
autopilot: {enabled: true}
`})
	if err == nil || !strings.Contains(err.Error(), "tracker") {
		t.Errorf("tracker none: err = %v", err)
	}
}

func TestLimitOverridesMerge(t *testing.T) {
	yaml := AutopilotLimits{MaxActiveTasks: 3, MaxTasksPerCycle: 3, MaxTasksPerDay: 10, MaxUsagePct: 80, IdleInterval: Duration(6 * time.Hour)}
	eff, src := yaml.Merge(LimitOverrides{})
	if eff != yaml || src["max_usage_pct"] != "yaml" {
		t.Fatalf("no overrides: %+v %v", eff, src)
	}
	var o LimitOverrides
	for _, kv := range [][2]string{{"max_usage_pct", "60%"}, {"idle_interval", "30m"}, {"max_tasks_per_day", "5"}} {
		if err := SetKey(&o, kv[0], kv[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := SetKey(&o, "nope", "1"); err == nil {
		t.Error("unknown key accepted")
	}
	if err := SetKey(&o, "max_active_tasks", "x"); err == nil {
		t.Error("bad int accepted")
	}
	eff, src = yaml.Merge(o)
	if eff.MaxUsagePct != 60 || eff.IdleInterval.D() != 30*time.Minute || eff.MaxTasksPerDay != 5 || eff.MaxActiveTasks != 3 ||
		src["max_usage_pct"] != "override" || src["max_active_tasks"] != "yaml" {
		t.Fatalf("merged = %+v %v", eff, src)
	}
	two := 2
	o2 := o.Update(LimitOverrides{MaxActiveTasks: &two})
	if e, _ := yaml.Merge(o2); e.MaxActiveTasks != 2 || e.MaxUsagePct != 60 {
		t.Fatalf("update = %+v", e)
	}
	bad := 0.0
	if e, _ := yaml.Merge(LimitOverrides{MaxUsagePct: &bad}); e.Validate() == nil {
		t.Error("0% accepted")
	}
}

func TestDefaultAutopilotPromptRenders(t *testing.T) {
	if _, err := RenderAutopilotPrompt(defaultAutopilotPrompt, AutopilotPrompt{}); err != nil {
		t.Fatal(err)
	}
}
