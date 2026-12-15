package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/protocol"

	"gopkg.in/yaml.v3"
)

const bundleProject = `
id: demo
tracker: {type: none}
repos:
  - {name: app, type: github, owner: o, repo: r, token: secret:T}
health: [%s]
`

// bundleWorker serves files as the bundle of project demo and returns a
// worker whose binary has sha "self".
func bundleWorker(t *testing.T, files map[string]string) *Worker {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/worker/bundle/demo" {
			rw.WriteHeader(404)
			return
		}
		json.NewEncoder(rw).Encode(map[string]any{"files": files})
	}))
	t.Cleanup(srv.Close)
	w, _ := newResultWorker(t, srv.URL)
	w.upd = &updater{w: w, selfSHA: "self"}
	return w
}

func bundleErrors(w *Worker) []string {
	var msgs []string
	for _, e := range w.errs.take() {
		if e.Op == "bundle" && e.Project == "demo" {
			msgs = append(msgs, e.Message)
		}
	}
	return msgs
}

// A field this binary does not know, while the server offers another binary,
// is reported as an outdated worker (#157).
func TestSyncBundlesUnknownFieldOutdated(t *testing.T) {
	unknown := map[string]string{
		"project.yaml":  fmt.Sprintf(bundleProject, `{name: net, check: "true", future_field: [linux]}`),
		"workflow.yaml": "steps: [{id: implement, type: set}]",
	}
	malformed := map[string]string{
		"project.yaml":  "id: demo\nrepos: [\n",
		"workflow.yaml": "steps: [{id: implement, type: set}]",
	}
	invalid := map[string]string{
		"project.yaml":  fmt.Sprintf(bundleProject, `{name: net, check: "true", steps: [nope]}`),
		"workflow.yaml": "steps: [{id: implement, type: set}]",
	}
	noProject := map[string]string{"workflow.yaml": "steps: [{id: implement, type: set}]"}
	unknownWorkflow := map[string]string{
		"project.yaml":  fmt.Sprintf(bundleProject, ""),
		"workflow.yaml": "steps: [{id: implement, type: set}]\nfuture_field: 1\n",
	}
	newer := &protocol.WorkerUpdate{Version: "v2", SHA256: "other"}
	label := "invalid bundle: worker desatualizado (versão " + Version + "); atualize o binário: "

	for _, c := range []struct {
		name    string
		files   map[string]string
		update  *protocol.WorkerUpdate
		labeled bool
		want    string
	}{
		{"unknown field, newer binary", unknown, newer, true, "field future_field not found in type config.HealthCheck"},
		{"unknown workflow field, newer binary", unknownWorkflow, newer, true, "field future_field not found in type config.Workflow"},
		{"unknown field, no update", unknown, nil, false, "field future_field not found in type config.HealthCheck"},
		{"unknown field, empty sha", unknown, &protocol.WorkerUpdate{Version: "v2"}, false, "field future_field not found"},
		{"unknown field, same sha", unknown, &protocol.WorkerUpdate{Version: "v1", SHA256: "self"}, false, "field future_field not found"},
		{"malformed yaml", malformed, newer, false, "project.yaml: yaml:"},
		{"validation", invalid, newer, false, `health net: unknown step "nope"`},
		{"no project.yaml", noProject, newer, false, "project.yaml not found"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := bundleWorker(t, c.files)
			w.syncBundles(context.Background(), map[string]string{"demo": "v1"}, c.update)
			msgs := bundleErrors(w)
			if len(msgs) != 1 {
				t.Fatalf("want one immediate bundle report, got %q", msgs)
			}
			msg := msgs[0]
			if !strings.Contains(msg, c.want) {
				t.Errorf("original error lost: %q", msg)
			}
			if c.labeled != strings.HasPrefix(msg, label) {
				t.Errorf("labeled=%v: %q", c.labeled, msg)
			}
			if !c.labeled && strings.Contains(msg, "desatualizado") {
				t.Errorf("unexpected label: %q", msg)
			}
			if !c.labeled && !strings.HasPrefix(msg, "invalid bundle: ") {
				t.Errorf("message changed: %q", msg)
			}
			if w.bundle("demo") != nil {
				t.Error("invalid bundle was loaded")
			}
			if !w.errOp("bundle:demo") {
				t.Error("failure streak cleared")
			}
		})
	}
}

// Without an updater (tests, dev builds) there is no binary to compare with.
func TestSyncBundlesNoUpdater(t *testing.T) {
	w := bundleWorker(t, map[string]string{
		"project.yaml":  fmt.Sprintf(bundleProject, `{name: net, check: "true", future_field: [linux]}`),
		"workflow.yaml": "steps: [{id: implement, type: set}]",
	})
	w.upd = nil
	w.syncBundles(context.Background(), map[string]string{"demo": "v1"}, &protocol.WorkerUpdate{SHA256: "other"})
	msgs := bundleErrors(w)
	if len(msgs) != 1 || strings.Contains(msgs[0], "desatualizado") || !strings.HasPrefix(msgs[0], "invalid bundle: project.yaml: ") {
		t.Fatalf("got %q", msgs)
	}
}

func TestSyncBundlesValidClearsError(t *testing.T) {
	w := bundleWorker(t, map[string]string{
		"project.yaml":  fmt.Sprintf(bundleProject, ""),
		"workflow.yaml": "steps: [{id: implement, type: set}]",
	})
	w.errs.fail("bundle", "demo", "old", true)
	w.errs.take()
	w.syncBundles(context.Background(), map[string]string{"demo": "v1"}, &protocol.WorkerUpdate{SHA256: "other"})
	if w.bundle("demo") == nil || w.errOp("bundle:demo") || len(bundleErrors(w)) != 0 {
		t.Fatal("valid bundle not loaded or error not cleared")
	}
}

func TestIsUnknownFieldErr(t *testing.T) {
	var v struct {
		A int `yaml:"a"`
	}
	unknown := strictUnmarshalForTest("b: 1", &v)
	typeErr := strictUnmarshalForTest("a: nope", &v)
	syntax := strictUnmarshalForTest("a: [", &v)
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
		if got := isUnknownFieldErr(c.err); got != c.want {
			t.Errorf("%v: got %v", c.err, got)
		}
	}
}

func strictUnmarshalForTest(s string, v any) error {
	dec := yaml.NewDecoder(strings.NewReader(s))
	dec.KnownFields(true)
	return dec.Decode(v)
}
