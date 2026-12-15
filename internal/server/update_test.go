package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/vcs"
	"github.com/joaovescudero/drover/internal/worker"
)

func shaOf(b string) string {
	s := sha256.Sum256([]byte(b))
	return hex.EncodeToString(s[:])
}

type updServer struct {
	s             *Server
	ts            *httptest.Server
	admin, worker *client.Client
	root, binDir  string
}

// newUpdServer starts a control plane whose worker_binaries_dir holds
// bins (file name -> content); bins nil = no dir at all.
func newUpdServer(t *testing.T, workflow string, bins map[string]string) *updServer {
	t.Helper()
	root := realTempDir(t)
	proj := filepath.Join(root, "projects", "acme")
	writeFile(t, filepath.Join(proj, "project.yaml"), `
id: acme
tracker: {type: none}
repos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]
`)
	writeFile(t, filepath.Join(proj, "workflow.yaml"), workflow)
	adminTok, wTok := strings.Repeat("a", 20), strings.Repeat("u", 20)
	t.Setenv("T_ADMIN_UPD", adminTok)
	t.Setenv("T_WK_UPD", wTok)
	t.Setenv("T_WK2_UPD", strings.Repeat("v", 20))
	binDir := filepath.Join(root, "workers")
	if bins != nil {
		os.MkdirAll(binDir, 0o755)
		for name, content := range bins {
			writeFile(t, filepath.Join(binDir, name), content)
		}
	}
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_ADMIN_UPD", Workers: map[string]string{"wk": "osenv:T_WK_UPD", "never": "osenv:T_WK2_UPD"},
		WorkerBinariesDir: &binDir, Version: "abc1234"}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)
	return &updServer{s: s, ts: ts, admin: client.New(ts.URL, adminTok), worker: client.New(ts.URL, wTok), root: root, binDir: binDir}
}

func (u *updServer) get(t *testing.T, id string) protocol.Worker {
	t.Helper()
	var ws []protocol.Worker
	if _, err := u.admin.Do(context.Background(), "GET", "/api/workers", nil, &ws); err != nil {
		t.Fatal(err)
	}
	for _, w := range ws {
		if w.ID == id {
			return w
		}
	}
	t.Fatalf("worker %s not listed", id)
	return protocol.Worker{}
}

func TestWorkerBinaryRoute(t *testing.T) {
	u := newUpdServer(t, "steps:\n  - {id: hello, type: log}\n", map[string]string{
		"drover-linux-amd64": "linux build", "drover-darwin-arm64": "mac build", "README": "ignored"})
	if len(u.s.bins) != 2 || u.s.bins["darwin/arm64"].sha != shaOf("mac build") {
		t.Fatalf("index: %+v", u.s.bins)
	}
	do := func(tok, path string) *http.Response {
		req, _ := http.NewRequest("GET", u.ts.URL+path, nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	wTok, aTok := u.worker.Token, u.admin.Token
	if r := do("", "/api/worker/binary/linux/amd64"); r.StatusCode != 401 {
		t.Fatalf("no token: %d", r.StatusCode)
	}
	if r := do(aTok, "/api/worker/binary/linux/amd64"); r.StatusCode != 401 {
		t.Fatalf("admin token: %d", r.StatusCode)
	}
	for _, p := range []string{"/api/worker/binary/windows/amd64", "/api/worker/binary/linux/..%2f..%2fdata", "/api/worker/binary/../README/x",
		"/api/worker/binary/linux-amd64/x"} {
		if r := do(wTok, p); r.StatusCode == 200 {
			t.Fatalf("%s served", p)
		}
	}
	r := do(wTok, "/api/worker/binary/darwin/arm64")
	body, _ := io.ReadAll(r.Body)
	if r.StatusCode != 200 || string(body) != "mac build" || r.Header.Get("X-Sha256") != shaOf("mac build") ||
		r.ContentLength != int64(len("mac build")) {
		t.Fatalf("download: %d %q %v", r.StatusCode, body, r.Header)
	}
}

func TestHeartbeatOffersUpdate(t *testing.T) {
	u := newUpdServer(t, "steps:\n  - {id: hello, type: log}\n", map[string]string{"drover-linux-amd64": "v2"})
	ctx := context.Background()
	want := shaOf("v2")
	hb := func(req protocol.HeartbeatRequest) *protocol.WorkerUpdate {
		t.Helper()
		req.Hostname = "h"
		var resp protocol.HeartbeatResponse
		if _, err := u.worker.Do(ctx, "POST", "/api/worker/heartbeat", req, &resp); err != nil {
			t.Fatal(err)
		}
		return resp.Update
	}
	on := &protocol.WorkerConfig{AutoUpdate: true}
	off := &protocol.WorkerConfig{AutoUpdate: false}
	old := protocol.HeartbeatRequest{OS: "linux", Arch: "amd64", BinarySHA256: shaOf("v1"), Base: on, Config: on}

	// older worker: no hash, no offer, shown as outdated
	if up := hb(protocol.HeartbeatRequest{Version: "16fccb4"}); up != nil {
		t.Fatalf("old worker offered %+v", up)
	}
	if w := u.get(t, "wk"); w.UpdateState != protocol.WorkerOutdated || w.ServerVersion != "abc1234" {
		t.Fatalf("old worker: %s %s", w.UpdateState, w.ServerVersion)
	}
	// configured worker that never connected: no verdict; "update now" refused
	if w := u.get(t, "never"); w.UpdateState != "" {
		t.Fatalf("never: %q", w.UpdateState)
	}
	if _, err := u.admin.Do(ctx, "POST", "/api/workers/never/update", nil, nil); err == nil {
		t.Fatal("force accepted for a worker that never connected")
	}
	if _, err := u.admin.Do(ctx, "POST", "/api/workers/ghost/update", nil, nil); err == nil {
		t.Fatal("force accepted for an unknown worker")
	}

	up := hb(old)
	if up == nil || up.SHA256 != want || up.Version != "abc1234" || up.Force {
		t.Fatalf("offer: %+v", up)
	}
	if w := u.get(t, "wk"); w.UpdateState != protocol.WorkerOutdated || w.ServerSHA256 != want || !w.AutoUpdate || w.OS != "linux" {
		t.Fatalf("outdated worker: %+v", w)
	}
	// up to date
	cur := old
	cur.BinarySHA256 = want
	if up := hb(cur); up != nil {
		t.Fatalf("up-to-date offered %+v", up)
	}
	if w := u.get(t, "wk"); w.UpdateState != protocol.WorkerUpdated {
		t.Fatalf("state %s", w.UpdateState)
	}
	// no binary for the OS/arch
	mac := old
	mac.OS, mac.Arch = "darwin", "arm64"
	if up := hb(mac); up != nil {
		t.Fatalf("offered without a binary: %+v", up)
	}
	if w := u.get(t, "wk"); w.UpdateState != protocol.WorkerNoBinary {
		t.Fatalf("state %s", w.UpdateState)
	}
	// auto_update off in worker.yaml
	yamlOff := old
	yamlOff.Base, yamlOff.Config = off, off
	if up := hb(yamlOff); up != nil {
		t.Fatalf("offered with auto_update off: %+v", up)
	}
	if w := u.get(t, "wk"); w.UpdateState != protocol.WorkerDisabled || w.AutoUpdate {
		t.Fatalf("state %s auto=%v", w.UpdateState, w.AutoUpdate)
	}
	// the server setting wins over worker.yaml (both ways)
	tr := true
	if _, err := u.admin.Do(ctx, "PUT", "/api/workers/wk/settings", protocol.WorkerSettings{AutoUpdate: &tr}, nil); err != nil {
		t.Fatal(err)
	}
	if up := hb(yamlOff); up == nil {
		t.Fatal("setting auto_update=true ignored")
	}
	fa := false
	if _, err := u.admin.Do(ctx, "PUT", "/api/workers/wk/settings", protocol.WorkerSettings{AutoUpdate: &fa}, nil); err != nil {
		t.Fatal(err)
	}
	if up := hb(old); up != nil {
		t.Fatalf("setting auto_update=false ignored: %+v", up)
	}
	// "update now" works with auto_update off, is handed over once...
	if _, err := u.admin.Do(ctx, "POST", "/api/workers/wk/update", nil, nil); err != nil {
		t.Fatal(err)
	}
	if w := u.get(t, "wk"); !w.UpdateForce || w.UpdateState != protocol.WorkerPending {
		t.Fatalf("forced: %+v", w)
	}
	if up := hb(old); up == nil || !up.Force || up.SHA256 != want {
		t.Fatalf("force not sent: %+v", up)
	}
	if up := hb(old); up != nil {
		t.Fatalf("force sent twice: %+v", up)
	}
	// ...and kept while the worker reports it is installing it
	inProgress := old
	inProgress.Update = &protocol.UpdateStatus{State: protocol.UpdateDraining, Target: want, Force: true, Waiting: 2}
	if up := hb(inProgress); up == nil || !up.Force {
		t.Fatalf("force dropped mid-update: %+v", up)
	}
	if w := u.get(t, "wk"); w.UpdateState != protocol.WorkerPending || w.Update.Waiting != 2 {
		t.Fatalf("pending: %+v", w)
	}
	failed := old
	failed.Update = &protocol.UpdateStatus{State: protocol.UpdateFailed, Target: want, Code: protocol.UpdateErrSHA, Error: "sha256 mismatch"}
	hb(failed)
	if w := u.get(t, "wk"); w.UpdateState != protocol.WorkerFailed || w.UpdateError != "sha256 mismatch" {
		t.Fatalf("failed: %+v", w)
	}
	// an up-to-date worker drops a pending force
	u.admin.Do(ctx, "POST", "/api/workers/wk/update", nil, nil)
	hb(cur)
	if w := u.get(t, "wk"); w.UpdateForce {
		t.Fatal("force left pending on an up-to-date worker")
	}
}

func TestNoWorkerBinariesDir(t *testing.T) {
	u := newUpdServer(t, "steps:\n  - {id: hello, type: log}\n", nil)
	if u.s.bins != nil {
		t.Fatalf("bins %+v", u.s.bins)
	}
	ctx := context.Background()
	var resp protocol.HeartbeatResponse
	u.worker.Do(ctx, "POST", "/api/worker/heartbeat", protocol.HeartbeatRequest{OS: "linux", Arch: "amd64", BinarySHA256: shaOf("x")}, &resp)
	if resp.Update != nil {
		t.Fatalf("offer without binaries: %+v", resp.Update)
	}
	if w := u.get(t, "wk"); w.UpdateState != "" {
		t.Fatalf("state %q", w.UpdateState)
	}
	if _, err := u.admin.Do(ctx, "POST", "/api/workers/wk/update", nil, nil); err == nil {
		t.Fatal("force accepted without binaries")
	}
	if r, _ := http.Get(u.ts.URL + "/api/worker/binary/linux/amd64"); r.StatusCode != 401 {
		t.Fatalf("status %d", r.StatusCode)
	}
}

// selfUpdateWorker starts a worker whose executable is a temp file ("old")
// with a fake exec; execs receives each exec call.
type selfUpdateWorker struct {
	exe   string
	execs chan string
	done  chan error
}

func startSelfUpdateWorker(t *testing.T, ctx context.Context, u *updServer, bare string, autoUpdate bool) *selfUpdateWorker {
	t.Helper()
	sw := &selfUpdateWorker{exe: filepath.Join(u.root, "bin", "drover"), execs: make(chan string, 4), done: make(chan error, 1)}
	os.MkdirAll(filepath.Dir(sw.exe), 0o755)
	if err := os.WriteFile(sw.exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(u.root, "wk", "secrets", "acme.env"), "T=tok\n")
	w, err := worker.New(&worker.Config{Server: u.ts.URL, Token: "osenv:T_WK_UPD", Name: "wk", DataDir: filepath.Join(u.root, "wk"),
		Capacity: 3, AutoUpdate: &autoUpdate, HeartbeatInterval: 50 * time.Millisecond}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	w.Executable = sw.exe
	w.Exec = func(argv0 string, _, _ []string) error { sw.execs <- argv0; return nil }
	w.Exit = func(c int) { t.Errorf("exit %d", c) }
	if bare != "" {
		w.NewVCS = func(config.RepoConfig, *secrets.Resolver) (vcs.Provider, error) { return localVCS{url: bare}, nil }
	}
	go func() { sw.done <- w.Run(ctx) }()
	return sw
}

func (sw *selfUpdateWorker) noExec(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case p := <-sw.execs:
		t.Fatalf("exec %s too early", p)
	case <-time.After(d):
	}
}

func (sw *selfUpdateWorker) waitExec(t *testing.T) {
	t.Helper()
	select {
	case p := <-sw.execs:
		if p != sw.exe {
			t.Fatalf("exec %s, want %s", p, sw.exe)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("worker did not exec the new binary")
	}
	select {
	case err := <-sw.done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after exec")
	}
}

func (u *updServer) createRun(t *testing.T, key string) string {
	t.Helper()
	var run protocol.Run
	if _, err := u.admin.Do(context.Background(), "POST", "/api/runs", protocol.CreateRunRequest{Project: "acme", TaskKey: key, Start: true}, &run); err != nil {
		t.Fatal(err)
	}
	return run.ID
}

func (u *updServer) run(t *testing.T, id string) protocol.Run {
	t.Helper()
	var d struct {
		Run protocol.Run `json:"run"`
	}
	if _, err := u.admin.Do(context.Background(), "GET", "/api/runs/"+id, nil, &d); err != nil {
		t.Fatal(err)
	}
	return d.Run
}

// TestSelfUpdateIdleE2E: an idle worker installs the server's binary and
// re-execs, with no one touching the host.
func TestSelfUpdateIdleE2E(t *testing.T) {
	bin := "drover-" + runtime.GOOS + "-" + runtime.GOARCH
	u := newUpdServer(t, "steps:\n  - {id: hello, type: log}\n", map[string]string{bin: "new build"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sw := startSelfUpdateWorker(t, ctx, u, "", true)
	sw.waitExec(t)
	if b, _ := os.ReadFile(sw.exe); string(b) != "new build" {
		t.Fatalf("executable: %q", b)
	}
}

// TestSelfUpdateWaitsForStepE2E: a shell step executing holds the update
// (pending, no new runs leased); it applies once the step ends and the run
// only waits for approval, which survives the restart.
func TestSelfUpdateWaitsForStepE2E(t *testing.T) {
	bin := "drover-" + runtime.GOOS + "-" + runtime.GOARCH
	release := filepath.Join(t.TempDir(), "release")
	u := newUpdServer(t, `
steps:
  - {id: ws, type: workspace.prepare}
  - {id: work, type: shell, with: {run: 'while [ ! -f "`+release+`" ]; do sleep 0.05; done'}}
  - {id: gate, type: approval, with: {message: "go?"}}
`, map[string]string{bin: "new build"})
	bare := gitInit(t, u.root)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// auto-update held off by the server setting until the step runs
	off, on := false, true
	if _, err := u.admin.Do(ctx, "PUT", "/api/workers/wk/settings", protocol.WorkerSettings{AutoUpdate: &off}, nil); err != nil {
		t.Fatal(err)
	}
	sw := startSelfUpdateWorker(t, ctx, u, bare, true)
	runID := u.createRun(t, "ACME-1")
	waitFor(t, 20*time.Second, "shell step running", func() bool { r := u.run(t, runID); return r.CurrentStep == "work" })
	if _, err := u.admin.Do(ctx, "PUT", "/api/workers/wk/settings", protocol.WorkerSettings{AutoUpdate: &on}, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "pending update", func() bool {
		w := u.get(t, "wk")
		return w.UpdateState == protocol.WorkerPending && w.Update != nil && w.Update.Waiting == 1
	})
	second := u.createRun(t, "ACME-2")
	sw.noExec(t, 700*time.Millisecond)
	if r := u.run(t, second); r.Status != protocol.StatusQueued {
		t.Fatalf("run leased while draining: %s", r.Status)
	}
	os.WriteFile(release, nil, 0o600)
	sw.waitExec(t)
	r := u.run(t, runID)
	if r.Status != protocol.StatusRunning || r.WaitingFor != "approval" {
		t.Fatalf("waiting run after update: status=%s waiting=%s msg=%q", r.Status, r.WaitingFor, r.Message)
	}
}

// TestSelfUpdateForceE2E: with auto_update off nothing happens until "update
// now", which interrupts the executing step; the run is not failed or
// cancelled (it resumes after the restart).
func TestSelfUpdateForceE2E(t *testing.T) {
	bin := "drover-" + runtime.GOOS + "-" + runtime.GOARCH
	u := newUpdServer(t, `
steps:
  - {id: ws, type: workspace.prepare}
  - {id: work, type: shell, with: {run: 'sleep 60'}}
`, map[string]string{bin: "new build"})
	bare := gitInit(t, u.root)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sw := startSelfUpdateWorker(t, ctx, u, bare, false)
	runID := u.createRun(t, "ACME-1")
	waitFor(t, 20*time.Second, "shell step running", func() bool { return u.run(t, runID).CurrentStep == "work" })
	waitFor(t, 5*time.Second, "disabled verdict", func() bool { return u.get(t, "wk").UpdateState == protocol.WorkerDisabled })
	sw.noExec(t, 300*time.Millisecond)

	if _, err := u.admin.Do(ctx, "POST", "/api/workers/wk/update", nil, nil); err != nil {
		t.Fatal(err)
	}
	sw.waitExec(t)
	if b, _ := os.ReadFile(sw.exe); string(b) != "new build" {
		t.Fatalf("executable: %q", b)
	}
	if r := u.run(t, runID); r.Status != protocol.StatusRunning || r.WorkerID != "wk" {
		t.Fatalf("interrupted run: status=%s worker=%s msg=%q", r.Status, r.WorkerID, r.Message)
	}
}

// realTempDir is t.TempDir with symlinks resolved: the worker's updater
// resolves its executable's path, and on macOS the temp dir (/var/...) is a
// symlink to /private/var/....
func realTempDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}
