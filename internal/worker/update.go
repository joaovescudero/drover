package worker

// Self-update: the control plane serves the worker binary for each OS/arch
// and, in the heartbeat, tells the worker the sha256 it should run. The
// worker downloads it next to its executable, stops taking new work
// (draining), waits until nothing is executing (or not, when forced), renames
// the new file over the executable and re-execs itself with the same PID, so
// launchd (KeepAlive SuccessfulExit=false) and systemd keep supervising it.
//
//	idle -> downloading -> draining -> applying -> exec
//	                 \___________\_______> failed (retry with backoff)

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/joaovescudero/drover/internal/procgroup"
	"github.com/joaovescudero/drover/internal/protocol"
)

const (
	// updateMaxAttempts failures for the same target sha stop the automatic
	// retries until the server distributes another binary (or "update now").
	updateMaxAttempts = 3
	// exitUpdateExec is the exit code when exec fails after the new binary
	// is in place: non-zero, so the supervisor starts it again.
	exitUpdateExec = 75
	// updateStopWait bounds how long runs get to stop before the exec.
	updateStopWait = 30 * time.Second
	// updatePoll is how often draining checks for the safe point.
	updatePoll = 500 * time.Millisecond
	// updateDownloadTimeout bounds one binary download.
	updateDownloadTimeout = 10 * time.Minute
)

// updateBackoff is the wait after the 1st, 2nd... failure for a target.
var updateBackoff = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}

// updateRecord is <data_dir>/update.json: attempts per target sha, kept
// across restarts so a broken update does not loop.
type updateRecord struct {
	Target   string    `json:"target"`
	Attempts int       `json:"attempts"`
	RetryAt  time.Time `json:"retry_at,omitempty"`
	Code     string    `json:"code,omitempty"`
	Error    string    `json:"error,omitempty"`
}

type updater struct {
	w       *Worker
	exe     string // the executable to replace (symlinks resolved)
	selfSHA string // sha256 of exe at boot
	file    string // update.json
	now     func() time.Time
	rename  func(oldpath, newpath string) error
	exec    func(argv0 string, argv, env []string) error
	exit    func(code int)

	draining atomic.Bool

	mu      sync.Mutex
	st      protocol.UpdateStatus
	rec     updateRecord
	force   bool
	running bool               // a download/drain/apply goroutine is active
	cancel  context.CancelFunc // aborts the running download/drain
	applied chan struct{}      // set when apply starts; closed if exec returns (tests)
}

// newUpdater hashes the running executable. It returns nil (self-update
// off) when the executable cannot be found or read.
func newUpdater(w *Worker) *updater {
	exe := w.Executable
	if exe == "" {
		p, err := os.Executable()
		if err != nil {
			w.log.Warn("self-update off: executable path unknown", "err", err)
			return nil
		}
		exe = p
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	sha, _, err := fileSHA(exe)
	if err != nil {
		w.log.Warn("self-update off: cannot hash executable", "path", exe, "err", err)
		return nil
	}
	u := &updater{w: w, exe: exe, selfSHA: sha, file: filepath.Join(w.cfg.DataDir, "update.json"),
		now: time.Now, rename: os.Rename, exec: syscall.Exec, exit: os.Exit}
	if w.Exec != nil {
		u.exec = w.Exec
	}
	if w.Exit != nil {
		u.exit = w.Exit
	}
	if b, err := os.ReadFile(u.file); err == nil {
		json.Unmarshal(b, &u.rec)
	}
	if u.rec.Target != "" && u.rec.Target == sha {
		w.log.Info("worker binary updated", "version", Version, "sha256", short(sha))
		u.rec = updateRecord{}
		os.Remove(u.file)
	}
	return u
}

func fileSHA(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func (u *updater) isDraining() bool { return u != nil && u.draining.Load() }

func (u *updater) sha() string {
	if u == nil {
		return ""
	}
	return u.selfSHA
}

// status is the heartbeat report (nil: nothing going on).
func (u *updater) status() *protocol.UpdateStatus {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.st.Target == "" {
		return nil
	}
	st := u.st
	return &st
}

func (u *updater) save() {
	if u.rec.Target == "" {
		os.Remove(u.file)
		return
	}
	b, _ := json.Marshal(u.rec)
	if err := os.WriteFile(u.file, b, 0o600); err != nil {
		u.w.log.Warn("self-update: cannot save state", "path", u.file, "err", err)
	}
}

// offer handles the heartbeat's Update (nil: the server wants nothing).
func (u *updater) offer(ctx context.Context, up *protocol.WorkerUpdate) {
	if u == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if up == nil || up.SHA256 == "" || up.SHA256 == u.selfSHA {
		if !u.force || up != nil {
			u.abortLocked() // auto_update turned off, or the server went back
		}
		return
	}
	if up.SHA256 != u.st.Target {
		u.abortLocked()
		u.force = false
		u.st = protocol.UpdateStatus{Target: up.SHA256, Path: u.exe}
		if u.rec.Target != up.SHA256 {
			u.rec = updateRecord{Target: up.SHA256}
			u.save()
		} else if u.rec.Attempts > 0 {
			u.failedLocked()
		}
	}
	if up.Force && !u.force {
		// "update now": skip the safe point and the backoff, retry even
		// after the attempts ran out.
		u.force = true
		u.st.Force = true
		u.rec.Attempts, u.rec.RetryAt = 0, time.Time{}
		u.save()
		u.w.log.Info("self-update forced from the server", "target", short(up.SHA256))
	}
	if !u.force && !u.w.wantsAutoUpdate() {
		u.abortLocked()
		return
	}
	if u.running {
		return
	}
	if !u.force && u.rec.Attempts > 0 {
		if u.rec.Attempts >= updateMaxAttempts || u.now().Before(u.rec.RetryAt) {
			return
		}
	}
	rctx, cancel := context.WithCancel(ctx)
	u.running, u.cancel = true, cancel
	go u.run(rctx, up.SHA256, up.Version)
}

// abortLocked stops a download or drain in progress (not an apply) and
// forgets the target; the running goroutine removes its temp file.
func (u *updater) abortLocked() {
	if u.st.State == protocol.UpdateApplying {
		return
	}
	if u.cancel != nil {
		u.cancel()
		u.cancel = nil
	}
	u.draining.Store(false)
	u.force = false
	u.st = protocol.UpdateStatus{}
}

// failedLocked shows the recorded failure of the current target.
func (u *updater) failedLocked() {
	u.st.State, u.st.Code, u.st.Error, u.st.Attempts = protocol.UpdateFailed, u.rec.Code, u.rec.Error, u.rec.Attempts
	u.st.RetryAt, u.st.Waiting = time.Time{}, 0
	if u.rec.Attempts < updateMaxAttempts {
		u.st.RetryAt = u.rec.RetryAt
	}
}

// setState updates the reported state if target is still the current one.
func (u *updater) setState(target, state string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.st.Target != target {
		return false
	}
	u.st.State = state
	if state != protocol.UpdateFailed {
		u.st.Code, u.st.Error, u.st.RetryAt = "", "", time.Time{}
	}
	return true
}

// fail records a failed attempt for target and schedules the retry.
func (u *updater) fail(target, code string, err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.running, u.cancel = false, nil
	u.draining.Store(false)
	if u.st.Target != target {
		return
	}
	u.force = false
	u.st.Force = false
	if u.rec.Target != target {
		u.rec = updateRecord{Target: target}
	}
	u.rec.Attempts++
	u.rec.Code, u.rec.Error = code, err.Error()
	u.rec.RetryAt = u.now().Add(updateBackoff[min(u.rec.Attempts, len(updateBackoff))-1])
	u.save()
	u.failedLocked()
	if u.rec.Attempts >= updateMaxAttempts {
		u.w.log.Error("self-update failed; giving up on this binary", "target", short(target), "attempts", u.rec.Attempts, "err", err)
	} else {
		u.w.log.Warn("self-update failed; will retry", "target", short(target), "attempt", u.rec.Attempts, "retry_at", u.rec.RetryAt, "err", err)
	}
}

// stopped ends a run that was aborted (no attempt counted).
func (u *updater) stopped() {
	u.mu.Lock()
	u.running = false
	u.mu.Unlock()
}

func (u *updater) run(ctx context.Context, target, version string) {
	if !u.setState(target, protocol.UpdateDownloading) {
		u.stopped()
		return
	}
	u.w.log.Info("self-update: downloading", "version", version, "target", short(target))
	tmp, code, err := u.download(ctx, target)
	if err != nil {
		if ctx.Err() != nil {
			u.stopped()
			return
		}
		u.fail(target, code, err)
		return
	}
	// State and flag change together under the lock abortLocked takes, so an
	// abort never leaves the worker draining.
	u.mu.Lock()
	if u.st.Target != target || ctx.Err() != nil {
		u.mu.Unlock()
		os.Remove(tmp)
		u.stopped()
		return
	}
	u.st.State, u.st.Code, u.st.Error, u.st.RetryAt = protocol.UpdateDraining, "", "", time.Time{}
	u.draining.Store(true)
	u.mu.Unlock()
	u.w.cancelLease()
	u.w.log.Info("self-update: downloaded; draining (no new work) until nothing executes", "target", short(target))
	t := time.NewTicker(updatePoll)
	defer t.Stop()
	for {
		n := u.w.pendingWork()
		u.mu.Lock()
		force := u.force
		if u.st.Target == target {
			u.st.Waiting = n
		}
		u.mu.Unlock()
		if n == 0 || force {
			break
		}
		select {
		case <-ctx.Done():
			os.Remove(tmp)
			u.stopped()
			u.w.log.Info("self-update: cancelled", "target", short(target))
			return
		case <-t.C:
		}
	}
	u.apply(ctx, target, tmp)
}

// download writes the server's binary to a temp file next to the
// executable (same filesystem, so the rename is atomic) and checks its hash.
func (u *updater) download(ctx context.Context, target string) (string, string, error) {
	f, err := os.CreateTemp(filepath.Dir(u.exe), ".drover-update-*")
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return "", protocol.UpdateErrPermission, fmt.Errorf("no permission to replace %s: %w", u.exe, err)
		}
		return "", protocol.UpdateErrApply, err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()
	dctx, cancel := context.WithTimeout(ctx, updateDownloadTimeout)
	defer cancel()
	h := sha256.New()
	if _, err := u.w.api.Download(dctx, "/api/worker/binary/"+runtime.GOOS+"/"+runtime.GOARCH, io.MultiWriter(f, h)); err != nil {
		return "", protocol.UpdateErrDownload, fmt.Errorf("download: %w", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != target {
		return "", protocol.UpdateErrSHA, fmt.Errorf("sha256 mismatch: got %s, want %s", short(got), short(target))
	}
	if err := f.Chmod(0o755); err != nil {
		return "", protocol.UpdateErrApply, err
	}
	if err := f.Close(); err != nil {
		return "", protocol.UpdateErrApply, err
	}
	ok = true
	return tmp, "", nil
}

// apply puts the new binary in place, stops everything and re-execs.
func (u *updater) apply(ctx context.Context, target, tmp string) {
	u.mu.Lock()
	if u.st.Target != target || ctx.Err() != nil {
		u.mu.Unlock()
		os.Remove(tmp)
		u.stopped()
		return
	}
	u.st.State, u.st.Waiting = protocol.UpdateApplying, 0
	force := u.force
	u.mu.Unlock()
	if err := u.rename(tmp, u.exe); err != nil {
		os.Remove(tmp)
		code := protocol.UpdateErrApply
		if errors.Is(err, fs.ErrPermission) {
			code, err = protocol.UpdateErrPermission, fmt.Errorf("no permission to replace %s: %w", u.exe, err)
		}
		u.fail(target, code, err)
		return
	}
	// The attempt counts before the exec: a new binary that cannot start
	// must not be installed over and over.
	u.mu.Lock()
	u.rec.Target = target
	u.rec.Attempts++
	u.rec.RetryAt = u.now().Add(updateBackoff[min(u.rec.Attempts, len(updateBackoff))-1])
	u.rec.Code, u.rec.Error = protocol.UpdateErrApply, "the new binary did not start"
	u.save()
	done := make(chan struct{})
	u.applied = done
	u.mu.Unlock()
	u.w.log.Info("self-update: restarting into the new binary", "target", short(target), "forced", force, "path", u.exe)
	u.w.stopForExec(updateStopWait)
	err := u.exec(u.exe, os.Args, os.Environ())
	if err != nil {
		u.w.log.Error("self-update: exec failed; exiting so the supervisor starts the new binary", "err", err)
		u.exit(exitUpdateExec)
	}
	close(done) // only reached with a test exec
}

// applying returns a channel closed when the apply in progress ends (nil:
// no apply started).
func (u *updater) applying() chan struct{} {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.applied
}

// ------------------------------------------------------------------ worker side

// wantsAutoUpdate is the effective auto_update (settings > worker.yaml, default on).
func (w *Worker) wantsAutoUpdate() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if a := w.settings.AutoUpdate; a != nil {
		return *a
	}
	return w.cfg.AutoUpdate == nil || *w.cfg.AutoUpdate
}

// pendingWork counts what a self-update waits for: runs executing a step
// (not those waiting on a person or CI), autopilot cycles, subscription
// pings, ingest and close passes and, failing those, busy agent slots (usage probes).
func (w *Worker) pendingWork() int {
	w.mu.Lock()
	var reps []*reporter
	n := len(w.cycles) + len(w.pinging) // subscription pings run even while draining (scheduled slots)
	for id := range w.active {
		if r := w.reps[id]; r != nil {
			reps = append(reps, r)
		} else {
			n++ // just leased, not reporting yet
		}
	}
	w.mu.Unlock()
	for _, r := range reps {
		r.mu.Lock()
		if r.last.WaitingFor == "" {
			n++
		}
		r.mu.Unlock()
	}
	if w.ingestBusy.Load() {
		n++
	}
	if w.closeBusy.Load() {
		n++
	}
	if n == 0 {
		n = w.slots.busy()
	}
	return n
}

// cancelLease aborts the lease request in flight (it long-polls), so no run
// is taken after draining starts.
func (w *Worker) cancelLease() {
	w.mu.Lock()
	c := w.leaseCancel
	w.mu.Unlock()
	if c != nil {
		c()
	}
}

// draining reports whether a self-update stopped new work.
func (w *Worker) draining() bool { return w.upd.isDraining() }

// stopForExec cancels every loop and run (runs stay leased to this host and
// resume after the restart), waits up to d for them to stop, kills process
// groups still in their grace period and releases caffeinate.
func (w *Worker) stopForExec(d time.Duration) {
	w.mu.Lock()
	stop := w.stopLoops
	w.mu.Unlock()
	if stop != nil {
		stop()
	}
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		w.mu.Lock()
		n := len(w.active) + len(w.cycles)
		w.mu.Unlock()
		if n == 0 && !w.ingestBusy.Load() && !w.closeBusy.Load() {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	procgroup.KillPending()
	w.awake.set(false, w.log)
}
