package server

import (
	"context"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
)

type projEnv struct {
	s     *Server
	ts    *httptest.Server
	admin *client.Client
	wk    map[string]*client.Client
	proj  string
	ctx   context.Context
}

const projYAML = `
id: alpha
hosts: [w1]
tracker: {type: github_issues, owner: o, repo: r, token: secret:T}
intake: {enabled: true, max_concurrent: 3}
ai: {model: opus, mcp_servers: {docs: {command: yaml-docs}}}
repos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]
`

func newProjEnv(t *testing.T) *projEnv {
	t.Helper()
	root := t.TempDir()
	proj := filepath.Join(root, "projects", "alpha")
	writeFile(t, filepath.Join(proj, "project.yaml"), projYAML)
	writeFile(t, filepath.Join(proj, "workflow.yaml"), "steps:\n  - {id: gate, type: approval}\n")
	toks := map[string]string{"T_PA": strings.Repeat("a", 20), "T_PW1": strings.Repeat("b", 20), "T_PW2": strings.Repeat("c", 20)}
	for k, v := range toks {
		t.Setenv(k, v)
	}
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_PA", Workers: map[string]string{"w1": "osenv:T_PW1", "w2": "osenv:T_PW2"}}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.bundle("alpha"); !ok {
		t.Fatalf("bundle not loaded: %v", s.projects["alpha"].err)
	}
	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)
	return &projEnv{s: s, ts: ts, admin: client.New(ts.URL, toks["T_PA"]), proj: proj, ctx: t.Context(),
		wk: map[string]*client.Client{"w1": client.New(ts.URL, toks["T_PW1"]), "w2": client.New(ts.URL, toks["T_PW2"])}}
}

func (e *projEnv) info(t *testing.T) protocol.ProjectInfo {
	t.Helper()
	var ps []protocol.ProjectInfo
	if _, err := e.admin.Do(e.ctx, "GET", "/api/projects", nil, &ps); err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if p.ID == "alpha" {
			return p
		}
	}
	t.Fatal("alpha not listed")
	return protocol.ProjectInfo{}
}

// workerBundle fetches the bundle like a worker and parses it the same way.
func (e *projEnv) workerBundle(t *testing.T, wk string) (*config.Bundle, error) {
	t.Helper()
	var raw struct {
		Version string            `json:"version"`
		Files   map[string]string `json:"files"`
	}
	if _, err := e.wk[wk].Do(e.ctx, "GET", "/api/worker/bundle/alpha", nil, &raw); err != nil {
		return nil, err
	}
	b, err := config.BundleFromFiles(raw.Files)
	if err != nil {
		t.Fatal(err)
	}
	if b.Version != raw.Version {
		t.Fatalf("worker computes version %s, server sent %s", b.Version, raw.Version)
	}
	return b, nil
}

func ptrOf[T any](v T) *T { return &v }

func TestProjectSettingsAPI(t *testing.T) {
	e := newProjEnv(t)
	b0, _ := e.s.bundle("alpha")
	v0 := b0.Version
	beat := func(wk string) protocol.HeartbeatResponse {
		t.Helper()
		var r protocol.HeartbeatResponse
		if _, err := e.wk[wk].Do(e.ctx, "POST", "/api/worker/heartbeat", protocol.HeartbeatRequest{}, &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := beat("w1"); strings.Join(r.Intake, ",") != "alpha" || r.Projects["alpha"] != v0 {
		t.Fatalf("heartbeat before: %+v", r)
	}

	// auth
	if _, err := client.New(e.ts.URL, "nope-nope-nope-nope").Do(e.ctx, "PUT", "/api/projects/alpha/settings", map[string]any{}, nil); err == nil {
		t.Fatal("PUT without admin token accepted")
	}
	if _, err := e.wk["w1"].Do(e.ctx, "DELETE", "/api/projects/alpha/settings", nil, nil); err == nil {
		t.Fatal("DELETE with worker token accepted")
	}
	if _, err := e.admin.Do(e.ctx, "PUT", "/api/projects/ghost/settings", map[string]any{}, nil); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("unknown project: %v", err)
	}

	// invalid overrides: 400 and nothing stored
	for name, bad := range map[string]string{
		"review_spec without refine": `{"ingest":{"enabled":true}}`,
		"unknown host":               `{"hosts":["ghost"]}`,
		"usage pct":                  `{"autopilot":{"max_usage_pct":150}}`,
		"max_concurrent":             `{"intake":{"max_concurrent":0}}`,
		"interval":                   `{"intake":{"interval":"5s"}}`,
		"mode":                       `{"external_writes":{"mode":"x"}}`,
		"skill":                      `{"skills":[{"name":"Bad","description":"d","body":"b"}]}`,
		"mcp":                        `{"mcp_servers":{"m":{"type":"http"}}}`,
		"unknown field":              `{"tracker":{}}`,
	} {
		req, _ := http.NewRequest("PUT", e.ts.URL+"/api/projects/alpha/settings", strings.NewReader(bad))
		req.Header.Set("Authorization", "Bearer "+strings.Repeat("a", 20))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 400 {
			t.Errorf("%s: status %d, want 400", name, res.StatusCode)
		}
	}
	if st, _ := e.s.store.ProjectSettings("alpha"); !st.Empty() {
		t.Fatalf("invalid settings stored: %+v", st)
	}

	// valid: applied on the server at once, version changes
	ps := protocol.ProjectSettings{
		Hosts:          &[]string{"w2"},
		AI:             &config.AISettings{Model: ptrOf("sonnet")},
		Intake:         &config.IntakeSettings{MaxConcurrent: ptrOf(1), Enabled: ptrOf(false)},
		ExternalWrites: &config.ExternalWrites{Mode: "internal"},
		Skills:         []protocol.Skill{{Name: "house", Description: "House rules", Body: "Be nice."}},
		MCPServers:     map[string]config.MCPServer{"docs": {Command: "panel-docs"}},
	}
	var saved protocol.ProjectSettings
	if _, err := e.admin.Do(e.ctx, "PUT", "/api/projects/alpha/settings", ps, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Version == "" || saved.UpdatedAt.IsZero() {
		t.Fatalf("saved = %+v", saved)
	}
	b1, _ := e.s.bundle("alpha")
	p := b1.Project
	if b1.Version == v0 || p.Intake.MaxConcurrent != 1 || p.Intake.Enabled || p.AI.Model != "sonnet" || p.ExternalWrites.Allow(config.WriteTaskComments) {
		t.Fatalf("not applied on server: %+v", p)
	}
	// hosts override moves the project to w2
	if got := e.s.projectsFor("w1", nil); len(got) != 0 {
		t.Fatalf("w1 still serves %v", got)
	}
	if got := e.s.projectsFor("w2", nil); strings.Join(got, ",") != "alpha" {
		t.Fatalf("w2 serves %v", got)
	}
	if r := beat("w2"); len(r.Intake) != 0 || r.Projects["alpha"] != b1.Version {
		t.Fatalf("heartbeat after (intake disabled, new version): %+v", r)
	}
	if _, err := e.workerBundle(t, "w1"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("w1 bundle: %v, want 403", err)
	}
	wb, err := e.workerBundle(t, "w2")
	if err != nil {
		t.Fatal(err)
	}
	if wb.Project.AI.Model != "sonnet" || wb.Project.AI.MCPServers["docs"].Command != "panel-docs" || len(wb.Project.Skills) != 1 {
		t.Fatalf("worker bundle not overridden: %+v skills=%+v", wb.Project.AI, wb.Project.Skills)
	}

	// GET /api/projects: settings, base, effective
	pi := e.info(t)
	if pi.Settings.Version != saved.Version || pi.Base == nil || pi.Effective == nil {
		t.Fatalf("info = %+v", pi)
	}
	if pi.Base.AI.Model != "opus" || pi.Base.Intake.MaxConcurrent != 3 || pi.Base.MCPServers["docs"].Command != "yaml-docs" ||
		pi.Effective.AI.Model != "sonnet" || strings.Join(pi.Effective.Hosts, ",") != "w2" || strings.Join(pi.Effective.Skills, ",") != "house" {
		t.Fatalf("base=%+v effective=%+v", pi.Base, pi.Effective)
	}

	// editing project.yaml on disk keeps the overrides on top
	writeFile(t, filepath.Join(e.proj, "project.yaml"), strings.Replace(projYAML, "max_concurrent: 3", "max_concurrent: 4", 1)+"name: Alpha Two\n")
	// a settings file dropped in the project dir is ignored
	writeFile(t, filepath.Join(e.proj, config.SettingsFile), `{"ai":{"model":"haiku"}}`)
	e.s.reloadProjects()
	b2, _ := e.s.bundle("alpha")
	if b2.Project.Name != "Alpha Two" || b2.Project.AI.Model != "sonnet" || b2.Project.Intake.MaxConcurrent != 1 {
		t.Fatalf("after disk edit: %+v", b2.Project)
	}
	if pi := e.info(t); pi.Base.Intake.MaxConcurrent != 4 {
		t.Fatalf("base after disk edit = %+v", pi.Base.Intake)
	}

	// DELETE goes back to project.yaml and the file-only hash
	if _, err := e.admin.Do(e.ctx, "DELETE", "/api/projects/alpha/settings", nil, nil); err != nil {
		t.Fatal(err)
	}
	b3, _ := e.s.bundle("alpha")
	base := e.s.projects["alpha"].base
	if b3.Version != base.Version || b3.Project.AI.Model != "opus" || !b3.Project.AllowsHost("w1") {
		t.Fatalf("after delete: %+v", b3.Project)
	}
	if _, ok := b3.Files[config.SettingsFile]; ok {
		t.Fatal("settings file shipped after delete")
	}
	if st, _ := e.s.store.ProjectSettings("alpha"); !st.Empty() {
		t.Fatalf("settings left: %+v", st)
	}
}

// A project invalid on disk keeps its last good version and refuses edits.
func TestProjectSettingsInvalidOnDisk(t *testing.T) {
	e := newProjEnv(t)
	if _, err := e.admin.Do(e.ctx, "PUT", "/api/projects/alpha/settings", protocol.ProjectSettings{AI: &config.AISettings{Model: ptrOf("sonnet")}}, nil); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(e.proj, "project.yaml"), "id: alpha\nbogus: 1\n")
	e.s.reloadProjects()
	b, ok := e.s.bundle("alpha")
	if !ok || b.Project.AI.Model != "sonnet" {
		t.Fatal("last good version lost")
	}
	pi := e.info(t)
	if pi.Error == "" || pi.Base != nil {
		t.Fatalf("info = %+v", pi)
	}
	_, err := e.admin.Do(e.ctx, "PUT", "/api/projects/alpha/settings", protocol.ProjectSettings{AI: &config.AISettings{Model: ptrOf("haiku")}}, nil)
	if err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("edit on invalid project: %v", err)
	}
	// reset still works
	if _, err := e.admin.Do(e.ctx, "DELETE", "/api/projects/alpha/settings", nil, nil); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(e.proj, "project.yaml"))
}

// Health hosts must be "*" or a server.yaml worker; a typo makes the project
// config invalid instead of silently disabling the check.
func TestHealthHostsValidated(t *testing.T) {
	e := newProjEnv(t)
	base, _ := e.s.bundle("alpha")
	for _, c := range []struct {
		hosts string
		ok    bool
	}{
		{"", true}, {"hosts: []", true}, {"hosts: ['*']", true}, {"hosts: [w1, w2]", true},
		{"hosts: [unknown-worker]", false}, {"hosts: [w1, w3]", false},
	} {
		files := maps.Clone(base.Files)
		files["project.yaml"] = projYAML + "health: [{name: net, check: \"true\", steps: [gate], " + c.hosts + "}]\n"
		b, err := config.BundleFromFiles(files)
		if err != nil {
			t.Fatalf("%s: %v", c.hosts, err)
		}
		err = e.s.checkBundle(b, "alpha")
		if c.ok != (err == nil) || (!c.ok && !strings.Contains(err.Error(), "health net: unknown host")) {
			t.Errorf("%q: err = %v", c.hosts, err)
		}
	}

	// Through the reload path: the error is reported and the last good version kept.
	writeFile(t, filepath.Join(e.proj, "project.yaml"), projYAML+"health: [{name: net, check: \"true\", steps: [gate], hosts: [unknown-worker]}]\n")
	e.s.reloadProjects()
	if _, ok := e.s.bundle("alpha"); !ok {
		t.Fatal("last good version lost")
	}
	e.s.cfg.ErrorReports = &ErrorReportsConfig{ConfigGrace: config.Duration(time.Nanosecond)}
	ent, fail := e.s.loadProject("alpha", projectRoot{protocol.ProjectSourceLocal, e.s.cfg.ProjectsDir}, protocol.ProjectSettings{})
	if ent.err == nil || !strings.Contains(ent.err.Error(), `health net: unknown host "unknown-worker" (server.yaml workers)`) {
		t.Fatalf("err = %v", ent.err)
	}
	if fail == nil || fail.Op != "project_config" || ent.bundle == nil {
		t.Fatalf("fail = %+v, kept bundle = %v", fail, ent.bundle != nil)
	}
}

// host_setup hosts follow the same rule as health hosts.
func TestHostSetupHostsValidated(t *testing.T) {
	e := newProjEnv(t)
	base, _ := e.s.bundle("alpha")
	for _, c := range []struct {
		hosts string
		ok    bool
	}{
		{"", true}, {"hosts: ['*']", true}, {"hosts: [w1, w2]", true}, {"hosts: [w1, w3]", false},
	} {
		files := maps.Clone(base.Files)
		files["project.yaml"] = projYAML + "host_setup: [{name: cli, run: \"true\", " + c.hosts + "}]\n"
		b, err := config.BundleFromFiles(files)
		if err != nil {
			t.Fatalf("%s: %v", c.hosts, err)
		}
		err = e.s.checkBundle(b, "alpha")
		if c.ok != (err == nil) || (!c.ok && !strings.Contains(err.Error(), "host_setup cli: unknown host")) {
			t.Errorf("%q: err = %v", c.hosts, err)
		}
	}
}
