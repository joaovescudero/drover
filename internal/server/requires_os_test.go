package server

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

type osEnv struct {
	s    *Server
	ts   *httptest.Server
	toks map[string]string
}

// newOSEnv: acme is served by lin, mac and old; beta only by lin and mac2.
func newOSEnv(t *testing.T) *osEnv {
	t.Helper()
	root := t.TempDir()
	for p, hosts := range map[string]string{"acme": "[lin, mac, old]", "beta": "[lin, mac2]"} {
		dir := filepath.Join(root, "projects", p)
		writeFile(t, filepath.Join(dir, "project.yaml"), "id: "+p+"\ntracker: {type: none}\nhosts: "+hosts+"\nrepos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]\n")
		writeFile(t, filepath.Join(dir, "workflow.yaml"), "steps:\n  - {id: hi, type: log, with: {message: hi}}\n")
	}
	e := &osEnv{toks: map[string]string{}}
	workers := map[string]string{}
	for i, w := range []string{"admin", "lin", "mac", "old", "mac2"} {
		tok := strings.Repeat(string(rune('a'+i)), 20)
		e.toks[w] = tok
		env := "T_OS_" + strings.ToUpper(w)
		t.Setenv(env, tok)
		if w != "admin" {
			workers[w] = "osenv:" + env
		}
	}
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_OS_ADMIN", Workers: workers}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"acme", "beta"} {
		if _, ok := s.bundle(p); !ok {
			t.Fatalf("%s not loaded: %v", p, s.projects[p].err)
		}
	}
	s.leaseWait = 10 * time.Millisecond
	e.s = s
	e.ts = httptest.NewServer(s.routes())
	t.Cleanup(e.ts.Close)
	return e
}

func (e *osEnv) do(t *testing.T, who, method, path string, body, out any) int {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.ts.URL+path, rd)
	req.Header.Set("Authorization", "Bearer "+e.toks[who])
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil && resp.StatusCode == 200 {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
	}
	return resp.StatusCode
}

func (e *osEnv) lease(t *testing.T, who, goos string, projects ...string) *protocol.Run {
	t.Helper()
	var lr protocol.LeaseResponse
	if code := e.do(t, who, "POST", "/api/worker/lease", protocol.LeaseRequest{Projects: projects, OS: goos}, &lr); code == 204 {
		return nil
	} else if code != 200 {
		t.Fatalf("lease %s: %d", who, code)
	}
	return lr.Run
}

func (e *osEnv) create(t *testing.T, project, key string, labels ...string) *protocol.Run {
	t.Helper()
	tj, _ := json.Marshal(map[string]any{"key": key, "labels": labels})
	r, err := e.s.store.CreateRun(project, key, "t", "", "", protocol.StatusQueued, tj)
	if err != nil || r == nil {
		t.Fatal(r, err)
	}
	return r
}

// TestLeaseByOS: the worker's OS from the lease request filters runs with
// an os: label; a worker without OS only gets runs without requirement;
// hosts: and os: combine.
func TestLeaseByOS(t *testing.T) {
	e := newOSEnv(t)
	mac := e.create(t, "acme", "A-1", "os:macos")
	if r := e.lease(t, "lin", "linux", "acme"); r != nil {
		t.Fatalf("linux worker leased %+v", r)
	}
	if r := e.lease(t, "old", "", "acme"); r != nil {
		t.Fatalf("worker without os leased %+v", r)
	}
	any := e.create(t, "acme", "A-2")
	if r := e.lease(t, "old", "", "acme"); r == nil || r.ID != any.ID {
		t.Fatalf("worker without os: %+v", r)
	}
	if r := e.lease(t, "mac", "darwin", "acme"); r == nil || r.ID != mac.ID || r.RequiresOS != "darwin" {
		t.Fatalf("darwin worker: %+v", r)
	}
	// hosts: beta is not served by mac; lin is linux: only mac2 takes it.
	beta := e.create(t, "beta", "B-1", "os:darwin")
	if r := e.lease(t, "mac", "darwin", "acme", "beta"); r != nil {
		t.Fatalf("mac (not in hosts) leased %+v", r)
	}
	if r := e.lease(t, "lin", "linux", "beta"); r != nil {
		t.Fatalf("lin (linux) leased %+v", r)
	}
	if r := e.lease(t, "mac2", "darwin", "beta"); r == nil || r.ID != beta.ID {
		t.Fatalf("mac2: %+v", r)
	}
}

// TestRequeueOSEndpoint: only the leasing worker of a running run, with a
// valid OS, may give it back to the queue.
func TestRequeueOSEndpoint(t *testing.T) {
	e := newOSEnv(t)
	r := e.create(t, "acme", "A-1")
	if l := e.lease(t, "lin", "linux", "acme"); l == nil || l.ID != r.ID {
		t.Fatalf("lease = %+v", l)
	}
	path := "/api/worker/runs/" + r.ID + "/requeue-os"
	no := false
	for _, c := range []struct {
		who  string
		body any
		code int
	}{
		{"lin", map[string]string{"requires_os": "windows"}, 400},
		{"lin", map[string]string{"requires_os": ""}, 400},
		{"mac", protocol.RequeueOSRequest{RequiresOS: "darwin"}, 409},
		{"lin", protocol.RequeueOSRequest{RequiresOS: "linux", Requeue: &no}, 204},
	} {
		if code := e.do(t, c.who, "POST", path, c.body, nil); code != c.code {
			t.Fatalf("%s %v: %d, want %d", c.who, c.body, code, c.code)
		}
	}
	if got, _ := e.s.store.GetRun(r.ID); got.Status != protocol.StatusRunning || got.RequiresOS != "linux" {
		t.Fatalf("after record = %+v", got)
	}
	if code := e.do(t, "lin", "POST", path, protocol.RequeueOSRequest{RequiresOS: "darwin"}, nil); code != 204 {
		t.Fatalf("requeue: %d", code)
	}
	got, _ := e.s.store.GetRun(r.ID)
	if got.Status != protocol.StatusQueued || got.WorkerID != "" || got.RequiresOS != "darwin" {
		t.Fatalf("after requeue = %+v", got)
	}
	if code := e.do(t, "lin", "POST", path, protocol.RequeueOSRequest{RequiresOS: "darwin"}, nil); code != 409 {
		t.Fatalf("requeue of a queued run: %d", code)
	}
	if code := e.do(t, "lin", "POST", "/api/worker/runs/nope/requeue-os", protocol.RequeueOSRequest{RequiresOS: "darwin"}, nil); code != 404 {
		t.Fatalf("unknown run: %d", code)
	}
	if l := e.lease(t, "lin", "linux", "acme"); l != nil {
		t.Fatalf("linux worker leased the requeued run")
	}
	if l := e.lease(t, "mac", "darwin", "acme"); l == nil || l.ID != r.ID {
		t.Fatalf("darwin lease = %+v", l)
	}
}

// TestRunsOSUnavailable: GET /api/runs and /api/runs/{id} expose
// requires_os and flag queued runs no online worker of that OS can take.
func TestRunsOSUnavailable(t *testing.T) {
	e := newOSEnv(t)
	mac := e.create(t, "acme", "A-1", "os:macos")
	lin := e.create(t, "acme", "A-2", "os:linux")
	betaMac := e.create(t, "beta", "B-1", "os:macos")
	plain := e.create(t, "acme", "A-3")
	beat := func(id, goos string) {
		if err := e.s.store.Heartbeat(id, protocol.HeartbeatRequest{Hostname: id, OS: goos}); err != nil {
			t.Fatal(err)
		}
	}
	beat("lin", "linux")
	beat("mac", "darwin") // serves acme only
	list := func() map[string]protocol.Run {
		var runs []protocol.Run
		if code := e.do(t, "admin", "GET", "/api/runs", nil, &runs); code != 200 {
			t.Fatalf("list: %d", code)
		}
		out := map[string]protocol.Run{}
		for _, r := range runs {
			out[r.ID] = r
		}
		return out
	}
	got := list()
	if r := got[mac.ID]; r.RequiresOS != "darwin" || r.OSUnavailable {
		t.Errorf("acme macos run = %+v", r)
	}
	if r := got[lin.ID]; r.RequiresOS != "linux" || r.OSUnavailable {
		t.Errorf("acme linux run = %+v", r)
	}
	if r := got[betaMac.ID]; r.RequiresOS != "darwin" || !r.OSUnavailable {
		t.Errorf("beta macos run (no darwin worker serves beta) = %+v", r)
	}
	if r := got[plain.ID]; r.RequiresOS != "" || r.OSUnavailable {
		t.Errorf("plain run = %+v", r)
	}
	var d struct {
		Run protocol.Run `json:"run"`
	}
	if code := e.do(t, "admin", "GET", "/api/runs/"+betaMac.ID, nil, &d); code != 200 || !d.Run.OSUnavailable {
		t.Fatalf("detail: %d %+v", code, d.Run)
	}
	raw := map[string]any{}
	e.do(t, "admin", "GET", "/api/runs/"+betaMac.ID, nil, &raw)
	if run, _ := raw["run"].(map[string]any); run["requires_os"] != "darwin" || run["os_unavailable"] != true {
		t.Fatalf("detail json = %v", raw["run"])
	}
}

// TestManualRunInvalidOSLabel: a run whose task carries an invalid os:
// label is created failed (task) with an error event.
func TestIngestRunInvalidOSLabel(t *testing.T) {
	e := newOSEnv(t)
	tj, _ := json.Marshal(map[string]any{"key": "A-9", "labels": []string{"os:windows"}})
	r, err := e.s.store.CreateRun("acme", "A-9", "t", "", "", protocol.StatusQueued, tj)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != protocol.StatusFailed || r.FailureKind != protocol.FailureTask ||
		!strings.Contains(r.Message, "use os:macos or os:linux") {
		t.Fatalf("run = %+v", r)
	}
	if l := e.lease(t, "lin", "linux", "acme"); l != nil {
		t.Fatalf("failed run leased: %+v", l)
	}
}
