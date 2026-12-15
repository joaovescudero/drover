package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

func hexSHA(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

type updHarness struct {
	ctx   context.Context // Run's loops context (stopLoops cancels it)
	w     *Worker
	u     *updater
	exe   string
	clock time.Time
	mu    sync.Mutex
	execs []string
	body  []byte // what the fake server serves
	hits  int
}

// newUpdHarness builds a worker whose executable is a temp file holding
// "old" and a fake control plane serving h.body as the binary.
func newUpdHarness(t *testing.T) *updHarness {
	t.Helper()
	h := &updHarness{body: []byte("new binary"), clock: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/worker/binary/"+runtime.GOOS+"/"+runtime.GOARCH {
			http.NotFound(w, r)
			return
		}
		h.mu.Lock()
		h.hits++
		body := h.body
		h.mu.Unlock()
		w.Write(body)
	}))
	t.Cleanup(ts.Close)
	root := realTempDir(t)
	t.Setenv("T_UPD", strings.Repeat("t", 20))
	w, err := New(&Config{Server: ts.URL, Token: "osenv:T_UPD", Name: "w", DataDir: filepath.Join(root, "data")},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	h.exe = filepath.Join(root, "bin", "drover")
	os.MkdirAll(filepath.Dir(h.exe), 0o755)
	if err := os.WriteFile(h.exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	w.Executable = h.exe
	w.Exec = func(argv0 string, argv, env []string) error {
		h.mu.Lock()
		h.execs = append(h.execs, argv0)
		h.mu.Unlock()
		return nil
	}
	w.Exit = func(int) { t.Error("unexpected exit") }
	h.w = w
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	h.ctx, w.stopLoops = ctx, stop
	h.u = newUpdater(w)
	h.u.now = func() time.Time { return h.clock }
	w.upd = h.u
	return h
}

func (h *updHarness) execCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.execs)
}

func (h *updHarness) waitIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		h.u.mu.Lock()
		running := h.u.running
		h.u.mu.Unlock()
		if !running {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("updater still running")
}

func waitCond(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func tempFiles(t *testing.T, dir string) []string {
	t.Helper()
	m, _ := filepath.Glob(filepath.Join(dir, ".drover-update-*"))
	return m
}

func TestUpdateAppliesWhenIdle(t *testing.T) {
	h := newUpdHarness(t)
	if h.u.selfSHA != hexSHA([]byte("old")) {
		t.Fatalf("self sha %s", h.u.selfSHA)
	}
	target := hexSHA(h.body)
	h.u.offer(context.Background(), &protocol.WorkerUpdate{Version: "v2", SHA256: target})
	waitCond(t, "exec", func() bool { return h.execCount() == 1 })
	if b, _ := os.ReadFile(h.exe); string(b) != "new binary" {
		t.Fatalf("executable not replaced: %q", b)
	}
	if fi, _ := os.Stat(h.exe); fi.Mode().Perm() != 0o755 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if h.execs[0] != h.exe {
		t.Fatalf("exec %q, want %q", h.execs[0], h.exe)
	}
	if left := tempFiles(t, filepath.Dir(h.exe)); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
	// the restarted process sees its own sha as the target and clears the record
	u2 := newUpdater(h.w)
	if u2.selfSHA != target || u2.rec.Target != "" {
		t.Fatalf("after restart: sha=%s rec=%+v", u2.selfSHA, u2.rec)
	}
	if _, err := os.Stat(u2.file); !os.IsNotExist(err) {
		t.Fatalf("update.json not removed: %v", err)
	}
}

func TestUpdateSHAMismatchBacksOff(t *testing.T) {
	h := newUpdHarness(t)
	target := hexSHA([]byte("what the server promised"))
	offer := func(force bool) {
		h.u.offer(context.Background(), &protocol.WorkerUpdate{SHA256: target, Force: force})
		h.waitIdle(t)
	}
	offer(false)
	st := h.u.status()
	if st == nil || st.State != protocol.UpdateFailed || st.Code != protocol.UpdateErrSHA || st.Attempts != 1 {
		t.Fatalf("status %+v", st)
	}
	if !st.RetryAt.Equal(h.clock.Add(time.Minute)) {
		t.Fatalf("retry at %v", st.RetryAt)
	}
	if b, _ := os.ReadFile(h.exe); string(b) != "old" || h.execCount() != 0 {
		t.Fatalf("executable touched: %q execs=%d", b, h.execCount())
	}
	if left := tempFiles(t, filepath.Dir(h.exe)); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
	// within the backoff nothing is downloaded
	offer(false)
	if h.hits != 1 {
		t.Fatalf("downloaded during backoff: %d", h.hits)
	}
	// after 1 min: second try, then 5 min, then 15 min... and stop at 3
	for i, wait := range []time.Duration{time.Minute, 5 * time.Minute} {
		h.clock = h.clock.Add(wait)
		offer(false)
		if st := h.u.status(); st.Attempts != i+2 || h.hits != i+2 {
			t.Fatalf("attempt %d: %+v hits=%d", i+2, st, h.hits)
		}
	}
	st = h.u.status()
	if !st.RetryAt.IsZero() {
		t.Fatalf("no retry expected after 3 attempts: %+v", st)
	}
	h.clock = h.clock.Add(time.Hour)
	offer(false)
	if h.hits != 3 {
		t.Fatalf("retried after giving up: %d", h.hits)
	}
	// persisted: a restart keeps the count for this target
	var rec updateRecord
	b, _ := os.ReadFile(h.u.file)
	json.Unmarshal(b, &rec)
	if rec.Target != target || rec.Attempts != 3 {
		t.Fatalf("update.json: %s", b)
	}
	u2 := newUpdater(h.w)
	u2.now = h.u.now
	h.w.upd = u2
	h.u = u2
	offer(false)
	if h.hits != 3 || u2.status().State != protocol.UpdateFailed {
		t.Fatalf("restart retried: hits=%d %+v", h.hits, u2.status())
	}
	// "update now" tries again
	offer(true)
	if h.hits != 4 {
		t.Fatalf("force did not retry: %d", h.hits)
	}
	// a new target starts over
	h.mu.Lock()
	h.body = []byte("v3")
	h.mu.Unlock()
	h.u.offer(context.Background(), &protocol.WorkerUpdate{SHA256: hexSHA([]byte("v3"))})
	waitCond(t, "exec", func() bool { return h.execCount() == 1 })
}

func TestUpdatePermissionDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	h := newUpdHarness(t)
	dir := filepath.Dir(h.exe)
	os.Chmod(dir, 0o555)
	defer os.Chmod(dir, 0o755)
	h.u.offer(context.Background(), &protocol.WorkerUpdate{SHA256: hexSHA(h.body)})
	h.waitIdle(t)
	st := h.u.status()
	if st.State != protocol.UpdateFailed || st.Code != protocol.UpdateErrPermission || st.Path != h.exe ||
		!strings.Contains(st.Error, "no permission to replace "+h.exe) {
		t.Fatalf("status %+v", st)
	}
	if h.hits != 0 || h.execCount() != 0 {
		t.Fatalf("hits=%d execs=%d", h.hits, h.execCount())
	}
}

func TestUpdateRenameFailureKeepsBinary(t *testing.T) {
	h := newUpdHarness(t)
	h.u.rename = func(string, string) error { return &os.LinkError{Op: "rename", Err: os.ErrPermission} }
	h.u.offer(context.Background(), &protocol.WorkerUpdate{SHA256: hexSHA(h.body)})
	h.waitIdle(t)
	if st := h.u.status(); st.State != protocol.UpdateFailed || st.Code != protocol.UpdateErrPermission {
		t.Fatalf("status %+v", st)
	}
	if b, _ := os.ReadFile(h.exe); string(b) != "old" || h.execCount() != 0 || h.w.draining() {
		t.Fatalf("exe=%q execs=%d draining=%v", b, h.execCount(), h.w.draining())
	}
	if left := tempFiles(t, filepath.Dir(h.exe)); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

func TestUpdateAutoUpdateOff(t *testing.T) {
	h := newUpdHarness(t)
	off := false
	h.w.cfg.AutoUpdate = &off
	h.u.offer(context.Background(), &protocol.WorkerUpdate{SHA256: hexSHA(h.body)})
	h.waitIdle(t)
	if h.hits != 0 || h.u.status() != nil {
		t.Fatalf("auto_update off downloaded: hits=%d %+v", h.hits, h.u.status())
	}
	if c := h.w.baseConfig(); c.AutoUpdate {
		t.Fatal("base config reports auto_update on")
	}
	// the server setting overrides worker.yaml
	on := true
	h.w.applySettings(&protocol.WorkerSettings{AutoUpdate: &on, Version: "1"})
	if !h.w.effectiveConfig().AutoUpdate {
		t.Fatal("effective config ignores the setting")
	}
	h.w.applySettings(nil)
	// a forced update applies anyway
	h.u.offer(context.Background(), &protocol.WorkerUpdate{SHA256: hexSHA(h.body), Force: true})
	waitCond(t, "exec", func() bool { return h.execCount() == 1 })
}

// fakeRun registers a run whose reporter says whether it waits on a
// person; like a real one it ends when the loops context is cancelled.
func fakeRun(h *updHarness, id, waitingFor string) {
	w := h.w
	rep := &reporter{}
	rep.last.WaitingFor = waitingFor
	w.mu.Lock()
	w.reps[id] = rep
	w.active[id] = func() {}
	w.mu.Unlock()
	go func() {
		<-h.ctx.Done()
		w.mu.Lock()
		delete(w.reps, id)
		delete(w.active, id)
		w.mu.Unlock()
	}()
}

func TestUpdateWaitsForSafePoint(t *testing.T) {
	h := newUpdHarness(t)
	fakeRun(h, "waiting", "approval") // parked on a gate: does not block
	fakeRun(h, "busy", "")
	h.u.offer(context.Background(), &protocol.WorkerUpdate{SHA256: hexSHA(h.body)})
	waitCond(t, "draining", func() bool {
		st := h.u.status()
		return st != nil && st.State == protocol.UpdateDraining && st.Waiting == 1
	})
	if !h.w.draining() {
		t.Fatal("not draining")
	}
	// draining blocks new work
	h.w.triggerIngest(context.Background())
	h.w.triggerClose(context.Background())
	h.w.syncAutopilot(context.Background(), []string{"p"})
	h.w.syncIntake(context.Background(), []string{"p"})
	if h.w.ingestBusy.Load() || h.w.closeBusy.Load() || len(h.w.cycles) != 0 || len(h.w.intake) != 0 {
		t.Fatalf("new work started while draining: ingest=%v close=%v cycles=%v intake=%v",
			h.w.ingestBusy.Load(), h.w.closeBusy.Load(), h.w.cycles, h.w.intake)
	}
	// an agent slot in use (usage probe) also blocks
	h.w.slots.tryAcquire()
	h.w.mu.Lock()
	delete(h.w.reps, "busy")
	delete(h.w.active, "busy")
	h.w.mu.Unlock()
	time.Sleep(3 * updatePoll)
	if h.execCount() != 0 {
		t.Fatal("applied while an agent slot was busy")
	}
	h.w.slots.release()
	waitCond(t, "exec", func() bool { return h.execCount() == 1 })
}

func TestUpdateForceSkipsSafePoint(t *testing.T) {
	h := newUpdHarness(t)
	ctx := context.Background()
	fakeRun(h, "busy", "")
	h.u.offer(ctx, &protocol.WorkerUpdate{SHA256: hexSHA(h.body)})
	waitCond(t, "draining", func() bool { st := h.u.status(); return st != nil && st.State == protocol.UpdateDraining })
	// the next heartbeat brings "update now"
	h.u.offer(ctx, &protocol.WorkerUpdate{SHA256: hexSHA(h.body), Force: true})
	if st := h.u.status(); !st.Force {
		t.Fatalf("force not reported: %+v", st)
	}
	waitCond(t, "exec", func() bool { return h.execCount() == 1 })
	if h.ctx.Err() == nil {
		t.Fatal("loops not stopped before exec")
	}
	h.w.mu.Lock()
	n := len(h.w.active)
	h.w.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d runs still active at exec", n)
	}
}

func TestUpdateCancelledWhenServerStopsAsking(t *testing.T) {
	h := newUpdHarness(t)
	fakeRun(h, "busy", "")
	h.u.offer(context.Background(), &protocol.WorkerUpdate{SHA256: hexSHA(h.body)})
	waitCond(t, "draining", func() bool { return h.w.draining() })
	h.u.offer(context.Background(), nil) // e.g. auto_update turned off
	h.waitIdle(t)
	if h.w.draining() || h.u.status() != nil || h.execCount() != 0 {
		t.Fatalf("draining=%v status=%+v", h.w.draining(), h.u.status())
	}
	if left := tempFiles(t, filepath.Dir(h.exe)); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

func TestUpdateExecFailureExits(t *testing.T) {
	h := newUpdHarness(t)
	code := make(chan int, 1)
	h.u.exec = func(string, []string, []string) error { return errors.New("exec format error") }
	h.u.exit = func(c int) { code <- c }
	h.u.offer(context.Background(), &protocol.WorkerUpdate{SHA256: hexSHA(h.body)})
	select {
	case c := <-code:
		if c != exitUpdateExec {
			t.Fatalf("exit %d", c)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no exit")
	}
	if b, _ := os.ReadFile(h.exe); string(b) != "new binary" {
		t.Fatalf("new binary not in place for the supervisor: %q", b)
	}
}

// realTempDir is t.TempDir with symlinks resolved: the updater resolves its
// executable's path, and on macOS the temp dir (/var/...) is a symlink to
// /private/var/....
func realTempDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}
