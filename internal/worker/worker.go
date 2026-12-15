// Package worker runs on each host. It connects outbound to the control
// plane (no inbound ports), polls trackers for the projects it owns, leases
// runs and executes workflows with project-scoped credentials and dirs.
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/attachments"
	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/engine"
	"github.com/joaovescudero/drover/internal/hoststats"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/quota"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/tracker"
	"github.com/joaovescudero/drover/internal/vcs"
	"github.com/joaovescudero/drover/internal/workspace"

	"gopkg.in/yaml.v3"
)

// Version is set at build time.
var Version = "dev"

// Config is worker.yaml.
type Config struct {
	Server   string   `yaml:"server"`
	Token    string   `yaml:"token"` // ref: osenv:X | file:/path
	Name     string   `yaml:"name"`  // informational; identity comes from the token
	DataDir  string   `yaml:"data_dir"`
	Projects []string `yaml:"projects"` // only serve these (empty = all assigned by server)
	Capacity int      `yaml:"capacity"` // runs held at once (most time is spent waiting on CI/review)
	// AgentSlots limits concurrently executing AI agents on this host (CPU/RAM
	// and subscription rate limits). Waiting runs do not use a slot.
	AgentSlots int `yaml:"agent_slots"`
	// KeepAwake stops macOS from idle-sleeping while a run is executing (not
	// while it only waits for approval/answers): sleep breaks container VM
	// networks and leases. Default true.
	KeepAwake *bool `yaml:"keep_awake"`
	// AutoUpdate lets the worker replace its own binary with the one the
	// control plane distributes, when nothing is executing. Default true.
	AutoUpdate *bool `yaml:"auto_update"`
	// CleanupWorkspaces removes a run's workspace and attachments from this
	// host when it ends succeeded or cancelled (failed runs keep theirs for
	// a retry). Default true; turn off to inspect finished runs.
	CleanupWorkspaces *bool `yaml:"cleanup_workspaces"`
	// HeartbeatInterval is how often the worker checks in (default 10s; tests shorten it).
	HeartbeatInterval time.Duration `yaml:"-"`
	// ResultBackoff is the backoff unit between retries of a job result
	// POST (default 2s; tests shorten it).
	ResultBackoff time.Duration `yaml:"-"`
}

func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	home, _ := os.UserHomeDir()
	if c.DataDir == "" {
		c.DataDir = filepath.Join(home, ".drover")
	}
	if strings.HasPrefix(c.DataDir, "~/") {
		c.DataDir = filepath.Join(home, c.DataDir[2:])
	}
	if !filepath.IsAbs(c.DataDir) {
		c.DataDir = filepath.Join(filepath.Dir(path), c.DataDir)
	}
	if c.Capacity == 0 {
		c.Capacity = 10
	}
	if c.AgentSlots == 0 {
		c.AgentSlots = 2
	}
	return &c, nil
}

type Worker struct {
	// NewVCS builds code host providers (tests inject fakes); default vcs.New.
	NewVCS func(config.RepoConfig, *secrets.Resolver) (vcs.Provider, error)
	// NewTracker builds trackers (tests inject fakes); default tracker.New.
	NewTracker func(config.TrackerConfig, *secrets.Resolver) (tracker.Tracker, error)
	// TitleAgent builds the agent runner (and its scratch dir) that writes
	// the titles of inbox briefings (tests inject fakes); default agentFor.
	TitleAgent func(*config.Bundle) (agent.Runner, string, error)
	// Executable is the binary self-update replaces (default os.Executable);
	// Exec and Exit replace syscall.Exec and os.Exit (tests).
	Executable string
	Exec       func(argv0 string, argv, env []string) error
	Exit       func(code int)

	cfg *Config
	api *client.Client
	log *slog.Logger

	mu       sync.Mutex
	bundles  map[string]*config.Bundle
	active   map[string]context.CancelFunc
	reps     map[string]*reporter // run -> reporter, to tell busy runs from waiting ones
	awake    keepAwake
	intake   map[string]context.CancelFunc
	assigned []string
	slots    *slotSem
	errs     *errTracker
	// settings are the server's overrides of worker.yaml (heartbeat).
	settings  protocol.WorkerSettings
	stats     *hoststats.Sampler
	cycles    map[string]string       // project -> autopilot cycle in progress ("" while claiming)
	usage     map[string]*model.Usage // latest quota reading per project
	quota     map[string]*quota.State // ai.quota state per subscription (heartbeat; capped ones only)
	quotaSubs map[string]string       // project -> subscription of quota
	probes    map[string]time.Time    // last usage probe per project
	// pinging marks projects with a subscription ping in progress;
	// pingResults are the finished ones not yet reported in a heartbeat.
	pinging     map[string]bool
	pingResults map[string]protocol.PingResult
	// runExec replaces execute (tests); default w.execute.
	runExec func(context.Context, *protocol.Run, json.RawMessage, *reporter) (string, error)
	// pingRunner builds the runner of pings and probes (tests); default agentFor.
	pingRunner func(*config.Bundle) (agent.Runner, string, error)
	// ingesting holds the inbox items being turned into tracker tasks; the
	// heartbeat reports them so the server keeps them claimed by this host.
	ingesting map[string]bool
	// ingestBusy is set while an ingest pass runs (at most one at a time).
	ingestBusy atomic.Bool
	// closing holds the closed runs whose tracker/PR part this host is doing
	// (reported in the heartbeat to keep their lease).
	closing map[string]bool
	// closeBusy is set while a close pass runs (at most one at a time).
	closeBusy atomic.Bool
	// queues are the open queues per project whose parent the intake poll
	// reads (from the heartbeat).
	queues map[string][]protocol.QueueTarget
	// upd is the self-updater (nil: off); stopLoops cancels Run's context
	// before a self-update re-execs.
	upd         *updater
	stopLoops   context.CancelFunc
	leaseCancel context.CancelFunc // aborts the lease request in flight
}

func New(cfg *Config, log *slog.Logger) (*Worker, error) {
	if cfg.Capacity <= 0 {
		cfg.Capacity = 10
	}
	if cfg.AgentSlots <= 0 {
		cfg.AgentSlots = 2
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = 10 * time.Second
	}
	if cfg.ResultBackoff <= 0 {
		cfg.ResultBackoff = defaultResultBackoff
	}
	tok, err := secrets.NewStatic("worker", nil).Resolve(cfg.Token)
	if err != nil || tok == "" {
		return nil, fmt.Errorf("worker token: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "secrets"), 0o700); err != nil {
		return nil, err
	}
	w := &Worker{cfg: cfg, api: client.New(cfg.Server, tok), log: log,
		bundles: map[string]*config.Bundle{}, active: map[string]context.CancelFunc{}, reps: map[string]*reporter{}, intake: map[string]context.CancelFunc{},
		slots: newSlotSem(cfg.AgentSlots), stats: &hoststats.Sampler{DiskPath: cfg.DataDir}, cycles: map[string]string{}, usage: map[string]*model.Usage{},
		probes: map[string]time.Time{}, pinging: map[string]bool{}, pingResults: map[string]protocol.PingResult{}, ingesting: map[string]bool{}, closing: map[string]bool{}}
	w.errs = newErrTracker(log, w.redactFor)
	return w, nil
}

// redactFor masks, before anything leaves this host, the secrets of the
// given project (when known) plus the worker token and Authorization headers.
func (w *Worker) redactFor(project, msg string) string {
	if project != "" {
		if sec, err := secrets.Load(filepath.Join(w.cfg.DataDir, "secrets"), project); err == nil {
			msg = sec.Redact(msg)
		}
	}
	return w.redactToken(msg)
}

func (w *Worker) redactToken(msg string) string {
	if tok := w.api.Token; len(tok) >= 6 {
		msg = strings.ReplaceAll(msg, tok, "***")
	}
	return secrets.RedactAuthorization(msg)
}

// transportError reports whether err never reached the server (connection
// refused, timeout...). Those are covered by the heartbeat tracker.
func transportError(err error) bool {
	var ue *url.Error
	return errors.As(err, &ue)
}

// Run blocks until ctx is cancelled. In-flight runs are aborted on shutdown;
// the control plane requeues them to this same host when it comes back.
func (w *Worker) Run(parent context.Context) error {
	ctx, stop := context.WithCancel(parent)
	defer stop()
	w.mu.Lock()
	w.stopLoops = stop
	w.mu.Unlock()
	w.upd = newUpdater(w)
	w.log.Info("worker starting", "server", w.cfg.Server, "data", w.cfg.DataDir, "capacity", w.cfg.Capacity,
		"version", Version, "sha256", short(w.upd.sha()))
	go w.stats.Run(ctx, 15*time.Second)
	go w.purgeTrash()
	// Run only returns after the heartbeat loop ends: it writes under DataDir
	// (project dirs of a new bundle).
	beating := make(chan struct{})
	go func() {
		defer close(beating)
		w.heartbeatLoop(ctx)
	}()
	defer func() {
		stop()
		<-beating
	}()
	go func() {
		t := time.NewTicker(errFlushPeriod)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				w.errs.flush(ctx, w.api)
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			// A self-update stops the loops before it execs: wait for it
			// (exec does not return; a failed exec exits the process).
			if done := w.upd.applying(); done != nil {
				select {
				case <-done:
				case <-parent.Done():
				}
			}
			return nil
		default:
		}
		if w.draining() {
			sleep(ctx, 2*time.Second)
			continue
		}
		w.mu.Lock()
		n := len(w.active)
		projects := append([]string(nil), w.assigned...)
		w.mu.Unlock()
		free := w.capacity() - n
		if free <= 0 || len(projects) == 0 {
			sleep(ctx, 2*time.Second)
			continue
		}
		var lr protocol.LeaseResponse
		// The lease long-polls; a self-update starting to drain cancels it.
		lctx, lcancel := context.WithCancel(ctx)
		w.mu.Lock()
		w.leaseCancel = lcancel
		w.mu.Unlock()
		got, err := w.api.Do(lctx, "POST", "/api/worker/lease", protocol.LeaseRequest{Projects: projects, OS: runtime.GOOS}, &lr)
		lcancel()
		if err != nil {
			if lctx.Err() != nil && ctx.Err() == nil {
				continue // draining
			}
			if ctx.Err() == nil {
				w.log.Warn("lease failed", "err", err)
				if !transportError(err) {
					w.errs.failErr("lease", "", "lease failed: ", err, false)
				}
				sleep(ctx, 5*time.Second)
			}
			continue
		}
		w.errs.ok("lease", "")
		if !got || lr.Run == nil {
			continue
		}
		w.startRun(ctx, lr)
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

func (w *Worker) activeIDs() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	ids := make([]string, 0, len(w.active))
	for id := range w.active {
		ids = append(ids, id)
	}
	return ids
}

func (w *Worker) heartbeatLoop(ctx context.Context) {
	host, _ := os.Hostname()
	started := time.Now()
	for {
		var resp protocol.HeartbeatResponse
		stats := w.stats.Latest()
		if stats != nil {
			stats.AgentsBusy = w.slots.busy()
			stats.Uptime = int64(time.Since(started).Seconds())
		}
		pings := w.takePingResults()
		_, err := w.api.Do(ctx, "POST", "/api/worker/heartbeat", protocol.HeartbeatRequest{
			Hostname: host, Projects: w.projectFilter(), ActiveRuns: w.activeIDs(), Capacity: w.capacity(), Version: Version,
			Usage: w.usageSnapshot(), AutopilotCycles: w.cycleIDs(), ActiveIngests: w.ingestIDs(),
			ActiveCloses: w.closeIDs(),
			Stats:        stats, Config: w.effectiveConfig(), Base: w.baseConfig(),
			OS: runtime.GOOS, Arch: runtime.GOARCH, BinarySHA256: w.upd.sha(), Update: w.upd.status(),
			Pings: pings,
		}, &resp)
		if err != nil {
			w.restorePingResults(pings)
			if ctx.Err() != nil {
				return
			}
			w.log.Warn("heartbeat failed", "err", err)
			w.errs.failErr("heartbeat", "", "heartbeat failed: ", err, false)
		} else {
			w.errs.ok("heartbeat", "")
			w.errs.flush(ctx, w.api) // reports queued while the server was away
			w.applySettings(resp.Settings)
			w.upd.offer(ctx, resp.Update)
			w.syncBundles(ctx, resp.Projects, resp.Update)
			w.syncIntake(ctx, resp.Intake)
			w.mu.Lock()
			w.queues = resp.Queues
			w.quota, w.quotaSubs = resp.Quota, resp.QuotaSubs
			w.mu.Unlock()
			if resp.Ingest {
				w.triggerIngest(ctx)
			}
			if resp.Close {
				w.triggerClose(ctx)
			}
			w.syncAutopilot(ctx, resp.Autopilot)
			w.syncUsageProbes(ctx, resp.UsageProbe)
			w.syncUsagePings(ctx, resp.UsagePing)
			for _, id := range resp.Cancel {
				w.mu.Lock()
				if cancel, ok := w.active[id]; ok {
					w.log.Info("cancelling run", "run", id)
					cancel()
				}
				w.mu.Unlock()
			}
		}
		if keepAwakeOS && w.wantsKeepAwake() {
			w.awake.set(w.busyRuns() > 0, w.log)
		}
		sleep(ctx, w.cfg.HeartbeatInterval)
		if ctx.Err() != nil {
			return
		}
	}
}

func (w *Worker) syncBundles(ctx context.Context, versions map[string]string, update *protocol.WorkerUpdate) {
	var assigned []string
	for p, ver := range versions {
		w.mu.Lock()
		cur := w.bundles[p]
		w.mu.Unlock()
		if cur == nil || cur.Version != ver {
			var raw struct {
				Files map[string]string `json:"files"`
			}
			if _, err := w.api.Do(ctx, "GET", "/api/worker/bundle/"+p, nil, &raw); err != nil {
				w.log.Error("fetch bundle", "project", p, "err", err)
				if ctx.Err() == nil {
					w.errs.fail("bundle", p, "fetch bundle: "+err.Error(), true)
				}
				continue
			}
			b, err := config.BundleFromFiles(raw.Files)
			if err != nil {
				w.log.Error("invalid bundle", "project", p, "err", err)
				w.errs.fail("bundle", p, w.invalidBundleMsg(err, update), true)
				continue
			}
			w.errs.ok("bundle", p)
			layout := workspace.NewLayout(w.cfg.DataDir, p)
			if err := layout.Ensure(&b.Project); err != nil {
				w.log.Error("prepare project dirs", "project", p, "err", err)
				w.errs.fail("prepare_dirs", p, "prepare project dirs: "+err.Error(), true)
				continue
			}
			w.errs.ok("prepare_dirs", p)
			w.mu.Lock()
			w.bundles[p] = b
			w.mu.Unlock()
			w.log.Info("project config loaded", "project", p, "version", b.Version)
		}
		assigned = append(assigned, p)
	}
	w.mu.Lock()
	w.assigned = assigned
	w.mu.Unlock()
}

// invalidBundleMsg is the error report for a bundle this worker rejected. A
// yaml field this binary does not know, while the control plane offers a
// different binary, almost always means the schema moved ahead of the worker
// : say so, keeping the original error. The offer is read from the
// heartbeat and not from the updater, which forgets it when auto_update is off.
func (w *Worker) invalidBundleMsg(err error, update *protocol.WorkerUpdate) string {
	self := w.upd.sha()
	if isUnknownFieldErr(err) && self != "" && update != nil && update.SHA256 != "" && update.SHA256 != self {
		return fmt.Sprintf("invalid bundle: outdated worker (version %s); update the binary: %s", Version, err)
	}
	return "invalid bundle: " + err.Error()
}

// isUnknownFieldErr reports whether err comes from a strict yaml decode that
// met a field missing from the target type.
func isUnknownFieldErr(err error) bool {
	var te *yaml.TypeError
	if !errors.As(err, &te) {
		return false
	}
	for _, e := range te.Errors {
		if strings.Contains(e, "not found in type") {
			return true
		}
	}
	return false
}

// newTracker builds a tracker through the NewTracker hook (default tracker.New).
func (w *Worker) newTracker(cfg config.TrackerConfig, sec *secrets.Resolver) (tracker.Tracker, error) {
	if w.NewTracker != nil {
		return w.NewTracker(cfg, sec)
	}
	return tracker.New(cfg, sec)
}

func (w *Worker) bundle(p string) *config.Bundle {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.bundles[p]
}

// projectSecrets loads only the project's secrets file. Paths that talk to
// the tracker or code host (intake, task creation, close) use it: they run
// no subprocess, so a missing secret_env entry (only exported to shell/agent
// steps) must not break them.
func (w *Worker) projectSecrets(b *config.Bundle) (*secrets.Resolver, error) {
	return secrets.Load(filepath.Join(w.cfg.DataDir, "secrets"), b.Project.ID)
}

// projectDeps builds isolated per-project dependencies, including the
// subprocess env, which fails when a secret_env entry is missing.
func (w *Worker) projectDeps(b *config.Bundle) (*secrets.Resolver, workspace.Layout, *workspace.Env, error) {
	p := &b.Project
	sec, err := w.projectSecrets(b)
	if err != nil {
		return nil, workspace.Layout{}, nil, err
	}
	layout := workspace.NewLayout(w.cfg.DataDir, p.ID)
	env, err := workspace.NewEnv(p, layout, sec)
	if err != nil {
		return nil, layout, nil, err
	}
	return sec, layout, env, nil
}

// ------------------------------------------------------------------ intake

func (w *Worker) syncIntake(ctx context.Context, owned []string) {
	if w.draining() {
		owned = nil // no new runs while a self-update waits
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	want := map[string]bool{}
	for _, p := range owned {
		want[p] = true
		if _, ok := w.intake[p]; !ok {
			ictx, cancel := context.WithCancel(ctx)
			w.intake[p] = cancel
			go w.intakeLoop(ictx, p)
		}
	}
	for p, cancel := range w.intake {
		if !want[p] {
			cancel()
			delete(w.intake, p)
		}
	}
}

func (w *Worker) intakeLoop(ctx context.Context, project string) {
	w.log.Info("intake started", "project", project)
	for ctx.Err() == nil {
		b := w.bundle(project)
		if b == nil {
			sleep(ctx, 5*time.Second)
			continue
		}
		if err := w.pollTracker(ctx, b); err != nil {
			w.log.Warn("intake poll failed", "project", project, "err", err)
			if ctx.Err() == nil {
				w.errs.failErr("intake", project, "intake poll failed: ", err, false)
			}
		} else {
			w.errs.ok("intake", project)
		}
		sleep(ctx, b.Project.Intake.Interval.D())
	}
}

func (w *Worker) pollTracker(ctx context.Context, b *config.Bundle) error {
	sec, err := w.projectSecrets(b)
	if err != nil {
		return err
	}
	tr, err := w.newTracker(b.Project.Tracker, sec)
	if err != nil {
		return err
	}
	tasks, err := tr.ListReady(ctx)
	if err != nil {
		return err
	}
	qerr := w.syncQueues(ctx, b.Project.ID, tr)
	if len(tasks) == 0 {
		return qerr
	}
	var res map[string]int
	if _, err := w.api.Do(ctx, "POST", "/api/worker/intake", protocol.IntakeRequest{Project: b.Project.ID, Tasks: tasks}, &res); err != nil {
		return err
	}
	if res["created"] > 0 {
		w.log.Info("intake created runs", "project", b.Project.ID, "n", res["created"])
	}
	return qerr
}

// syncQueues reads the sub-tasks and blockers of each open queue's parent
// and sends them to the server, which advances the queue's state machine.
func (w *Worker) syncQueues(ctx context.Context, project string, tr tracker.Tracker) error {
	w.mu.Lock()
	targets := w.queues[project]
	w.mu.Unlock()
	if len(targets) == 0 {
		return nil
	}
	rel, ok := tracker.AsRelations(tr)
	if !ok {
		return fmt.Errorf("queues: tracker %q cannot read sub-tasks", b2tracker(tr))
	}
	var errs []error
	for _, t := range targets {
		parent, kids, err := rel.Children(ctx, t.ParentKey)
		if err != nil {
			errs = append(errs, fmt.Errorf("queue %s: %w", t.ID, err))
			continue
		}
		snap := protocol.QueueSnapshot{Parent: parent, Children: kids}
		if snap.Children == nil {
			snap.Children = []model.Child{}
		}
		if _, err := w.api.Do(ctx, "POST", "/api/worker/queues/"+url.PathEscape(t.ID)+"/snapshot", snap, nil); err != nil {
			errs = append(errs, fmt.Errorf("queue %s: %w", t.ID, err))
		}
	}
	return errors.Join(errs...)
}

func b2tracker(tr tracker.Tracker) string { return fmt.Sprintf("%T", tr) }

// ------------------------------------------------------------------ ingest

// triggerIngest starts an ingest pass in the background unless one is
// already running. Creating tracker tasks can take minutes (slow trackers,
// attachment downloads) and must never delay the heartbeat; the next
// heartbeat triggers again once the running pass ends.
func (w *Worker) triggerIngest(ctx context.Context) {
	if w.draining() {
		return
	}
	if !w.ingestBusy.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer w.ingestBusy.Store(false)
		w.processIngest(ctx)
	}()
}

func (w *Worker) ingestIDs() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	ids := make([]string, 0, len(w.ingesting))
	for id := range w.ingesting {
		ids = append(ids, id)
	}
	return ids
}

func (w *Worker) setIngesting(id string, on bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if on {
		w.ingesting[id] = true
	} else {
		delete(w.ingesting, id)
	}
}

// processIngest turns briefings from the inbox into tracker tasks.
func (w *Worker) processIngest(ctx context.Context) {
	var items []protocol.Ingest
	if _, err := w.api.Do(ctx, "GET", "/api/worker/ingest", nil, &items); err != nil {
		w.log.Warn("ingest claim failed", "err", err)
		if ctx.Err() == nil {
			w.errs.failErr("ingest_claim", "", "ingest claim failed: ", err, false)
		}
		return
	}
	w.errs.ok("ingest_claim", "")
	for _, in := range items {
		w.processIngestItem(ctx, in)
	}
}

// processIngestItem creates the tracker task of one claimed ingest and
// reports the result. While it runs, the ingest is listed in the heartbeat.
func (w *Worker) processIngestItem(ctx context.Context, in protocol.Ingest) {
	w.setIngesting(in.ID, true)
	defer w.setIngesting(in.ID, false)
	res := protocol.IngestResult{}
	b := w.bundle(in.Project)
	if b == nil {
		res.Error = "project config not loaded on worker"
	} else {
		in.Title, res.Calls = w.ingestTitle(ctx, b, in)
		if t, err := w.createTask(ctx, b, in); err != nil {
			res.Error = w.redactFor(in.Project, err.Error())
		} else {
			res.Task = &t
		}
	}
	// postResult retries temporary failures while the deferred
	// setIngesting(false) keeps the ingest in the heartbeat (lease renewed),
	// so a lost result does not make another attempt create a second task.
	if err := w.postResult(ctx, "/api/worker/ingest/"+in.ID+"/result", res); err != nil {
		if isConflict(err) {
			// Re-claimed by another worker (or already finished; on a
			// retry, possibly by an earlier attempt whose response was
			// lost): not an error of ours. A tracker task created here
			// may stay orphaned; the log makes it visible.
			w.log.Warn("ingest claim lost", "ingest", in.ID, "project", in.Project, "task", taskKey(res), "err", err)
			return
		}
		w.log.Warn("ingest result failed", "ingest", in.ID, "err", err)
		if ctx.Err() == nil {
			w.errs.failErr("ingest_result", "", "ingest result failed: ", err, false)
		}
		return
	}
	w.errs.ok("ingest_result", "")
	w.log.Info("ingest processed", "project", in.Project, "ingest", in.ID, "task", taskKey(res), "err", res.Error)
}

func taskKey(r protocol.IngestResult) string {
	if r.Task == nil {
		return ""
	}
	return r.Task.Key
}

func (w *Worker) createTask(ctx context.Context, b *config.Bundle, in protocol.Ingest) (model.Task, error) {
	pol := b.Project.ExternalWrites
	if !pol.Allow(config.WriteTaskCreate) {
		// Company does not allow creating tasks in its tracker: keep it internal.
		key := in.ID
		if i := strings.LastIndex(key, "-"); i >= 0 && len(key)-i > 7 {
			key = key[i+1 : i+7]
		}
		return model.Task{Key: "IN-" + strings.ToUpper(key), Title: in.Title, Description: in.Briefing,
			Labels: in.Labels, Status: "internal", Internal: true}, nil
	}
	sec, err := w.projectSecrets(b)
	if err != nil {
		return model.Task{}, err
	}
	tcfg := b.Project.Tracker
	if !pol.Allow(config.WriteTaskLabels) {
		tcfg.Create.Labels = nil // defaults would add labels the company does not allow
	}
	base, err := w.newTracker(tcfg, sec)
	if err != nil {
		return model.Task{}, err
	}
	tr := tracker.Guard(base, tcfg, pol, func(kind, what, content string) {
		w.log.Info("ingest kept internal", "project", b.Project.ID, "kind", kind, "what", what)
	})
	desc := in.Briefing + "\n\n---\n_Briefing added via drover ingest (" + in.ID + "). It will be refined before implementation._"
	draft := model.TaskDraft{Title: in.Title, Description: desc, Labels: in.Labels,
		Warn: func(msg string) { w.log.Warn("ingest", "project", b.Project.ID, "ingest", in.ID, "msg", msg) }}
	// Images pasted in the briefing go with the new task (Jira attachments,
	// GitHub via gh --attach). Problems here never fail the ingest.
	if ids := attachments.IDs(in.Briefing); len(ids) > 0 {
		layout := workspace.NewLayout(w.cfg.DataDir, b.Project.ID)
		dir := filepath.Join(layout.Tmp(), "ingest-"+in.ID)
		defer os.RemoveAll(dir)
		files, errs := attachments.Materialize(ctx, w.fetcher(), dir, ids)
		for id, err := range errs {
			draft.Warnf("could not download attachment %s: %v", id, err)
		}
		for _, f := range files {
			draft.Attachments = append(draft.Attachments, model.LocalAttachment{ID: f.ID, Name: f.Name, Path: f.Path, Mime: f.Mime})
		}
		draft.WorkDir = dir
	}
	return tr.Create(ctx, draft)
}

// fetcher downloads attachments from the control plane (only those of the
// projects this worker serves).
func (w *Worker) fetcher() attachments.Fetcher { return apiFetcher{w.api} }

type apiFetcher struct{ api *client.Client }

func (f apiFetcher) Fetch(ctx context.Context, id string) (string, string, []byte, error) {
	data, h, err := f.api.GetRaw(ctx, "/api/worker/attachments/"+url.PathEscape(id), attachments.MaxSize)
	if err != nil {
		return "", "", nil, err
	}
	name := ""
	if _, p, err := mime.ParseMediaType(h.Get("Content-Disposition")); err == nil {
		name = p["filename"]
	}
	return name, h.Get("Content-Type"), data, nil
}

// ------------------------------------------------------------------ runs

func (w *Worker) startRun(ctx context.Context, lr protocol.LeaseResponse) {
	run := lr.Run
	rctx, cancel := context.WithCancel(ctx)
	w.mu.Lock()
	if _, busy := w.active[run.ID]; busy {
		// Re-leased while still executing here (lease expired during sleep or
		// a network outage): keep the running execution, never run it twice.
		w.mu.Unlock()
		cancel()
		w.log.Warn("run leased again while still executing; keeping current execution", "run", run.ID)
		return
	}
	w.active[run.ID] = cancel
	w.mu.Unlock()
	go func() {
		defer func() {
			cancel()
			w.mu.Lock()
			delete(w.active, run.ID)
			w.mu.Unlock()
		}()
		rep := newReporter(w.api, run.ID)
		rep.redact = w.redactToken
		rep.log = w.log
		if w.cfg != nil {
			rep.backoff = w.cfg.ResultBackoff
		}
		defer rep.Close()
		w.mu.Lock()
		w.reps[run.ID] = rep
		w.mu.Unlock()
		defer func() {
			w.mu.Lock()
			delete(w.reps, run.ID)
			w.mu.Unlock()
		}()
		execute := w.execute
		if w.runExec != nil {
			execute = w.runExec
		}
		status, err := execute(rctx, run, lr.Task, rep)
		if errors.Is(err, errRequeuedOS) {
			// Given back to the queue for a worker of another OS: not a
			// failure, nothing to finalize.
			w.log.Info("run requires another OS; requeued", "run", run.ID, "project", run.Project, "err", err)
			return
		}
		if ctx.Err() != nil {
			// worker shutting down: leave the run "running" so its lease
			// expires and it is requeued to this host.
			w.log.Info("worker stopping; run will resume later", "run", run.ID)
			return
		}
		msg := ""
		if err != nil {
			msg = err.Error()
			rep.Event("", "error", msg)
		}
		if status == protocol.StatusCancelled {
			msg = "cancelled"
		}
		// The workspace leaves before the terminal status: a retry only
		// exists once the server sees it, so it never finds a half-deleted
		// checkout here.
		trash := w.discardWorkspace(run, status)
		rep.finalize(status, msg, classify(status, err))
		w.log.Info("run finished", "run", run.ID, "project", run.Project, "status", status, "err", err)
		if trash != "" {
			go w.removeTrash(run, trash)
		}
	}()
}

func (w *Worker) execute(ctx context.Context, run *protocol.Run, taskRaw json.RawMessage, rep *reporter) (status string, err error) {
	defer func() {
		if r := recover(); r != nil {
			status, err = protocol.StatusFailed, fmt.Errorf("panic: %v", r)
		}
	}()
	b := w.bundle(run.Project)
	if b == nil {
		return protocol.StatusFailed, fmt.Errorf("project %s config not loaded on this worker", run.Project)
	}
	sec, layout, env, err := w.projectDeps(b)
	if err != nil {
		return protocol.StatusFailed, err
	}
	rep.setRedact(func(s string) string { return w.redactToken(sec.Redact(s)) })
	tr, err := w.newTracker(b.Project.Tracker, sec)
	if err != nil {
		return protocol.StatusFailed, err
	}
	hostExtras := w.hostExtras()
	runner, err := agent.New(&b.Project, layout, env, sec, hostExtras)
	if err != nil {
		return protocol.StatusFailed, err
	}
	runner = &slotRunner{Runner: runner, slots: w.slots, rep: rep, onUsage: w.noteUsage(run.Project)}
	st, err := engine.LoadState(run.State)
	if err != nil {
		return protocol.StatusFailed, fmt.Errorf("corrupt run state: %w", err)
	}
	if st == nil {
		var t model.Task
		json.Unmarshal(taskRaw, &t)
		if t.Key == "" {
			t.Key = run.TaskKey
		}
		st = engine.NewState(t, run.Repo)
	}
	if run.Repo != "" {
		st.Repo = run.Repo
	}
	// Refresh the task (description, latest comments) at each (re)start.
	if st.Task.Internal {
		// lives only in drover; nothing to refresh
	} else if fresh, err := tr.Get(ctx, st.Task.Key); err == nil {
		st.RefreshTask(fresh) // keeps origin and the refined spec in front of agents
	} else {
		rep.Event("", "warn", "could not refresh task from tracker: "+err.Error())
	}
	// The task's os: label may only be known (manual run) or changed now:
	// check it before any step, health check or external effect.
	if err := w.checkRunOS(ctx, run, st.Task.Labels, rep); err != nil {
		return protocol.StatusFailed, err
	}
	st.ResetForRetry(run.StartStep)
	wf := b.WorkflowFor(st.Repo)
	if wf == nil {
		return protocol.StatusFailed, errors.New("no workflow")
	}
	rep.Event("", "info", fmt.Sprintf("executing workflow %s (config %s) on %s", wf.Name, b.Version, w.cfg.Name))
	eng := &engine.Engine{
		RunID: run.ID, Worker: w.cfg.Name, Bundle: b, Project: &b.Project, Workflow: wf, State: st,
		Layout: layout, Env: env, Secrets: sec, Tracker: tr, Agent: runner, Reporter: rep, HostExtras: hostExtras,
		Attachments: w.fetcher(), NewVCS: w.NewVCS, QuotaGate: w.quotaGate(run.Project),
	}
	return eng.Execute(ctx)
}

// errRequeuedOS is returned by execute when the run was given back to the
// queue because its task requires another OS than this worker's.
var errRequeuedOS = errors.New("run requires another OS; requeued")

// workerOS is the OS checked against the task's os: label (a var for tests).
var workerOS = runtime.GOOS

// checkRunOS checks the refreshed task's os: label against this worker. An
// invalid label fails the run (a task failure); another OS gives the run
// back to the queue (errRequeuedOS) so a worker of that OS takes it; the
// same OS records the requirement on the run when it was not known yet.
func (w *Worker) checkRunOS(ctx context.Context, run *protocol.Run, labels []string, rep *reporter) error {
	goos, err := model.RequiredOS(labels)
	if err != nil {
		return err
	}
	if goos == "" || (goos == workerOS && goos == run.RequiresOS) {
		return nil
	}
	requeue := goos != workerOS
	path := "/api/worker/runs/" + run.ID + "/requeue-os"
	if requeue {
		// The run stops being ours with the requeue: send our events first.
		rep.flush()
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, err = w.api.Do(cctx, "POST", path, protocol.RequeueOSRequest{RequiresOS: goos, Requeue: &requeue}, nil)
	if !requeue {
		if err != nil {
			rep.Event("", "warn", "could not record the os: requirement on the run: "+err.Error())
		}
		return nil
	}
	if err != nil {
		// Never run on the wrong OS: drop the run; its lease expires and the
		// next lease here checks again.
		w.log.Warn("requeue for another OS failed", "run", run.ID, "err", err)
	}
	return fmt.Errorf("%w (requires %s, worker is %s)", errRequeuedOS, goos, workerOS)
}

// ------------------------------------------------------------------ reporter

// reporter batches events and forwards state updates to the control plane.
type reporter struct {
	api   *client.Client
	runID string

	mu      sync.Mutex
	pending []protocol.Event
	last    protocol.RunUpdate
	done    chan struct{}
	wg      sync.WaitGroup
	// redact masks secrets in what may leave the host as an error report
	// (error/warn events and the final message).
	redact func(string) string
	// log and backoff are used by finalize (nil log: no logging; zero
	// backoff: defaultResultBackoff).
	log     *slog.Logger
	backoff time.Duration
}

func (r *reporter) setRedact(f func(string) string) {
	r.mu.Lock()
	r.redact = f
	r.mu.Unlock()
}

func (r *reporter) mask(s string) string {
	r.mu.Lock()
	f := r.redact
	r.mu.Unlock()
	if f == nil {
		return s
	}
	return f(s)
}

func newReporter(api *client.Client, runID string) *reporter {
	r := &reporter{api: api, runID: runID, done: make(chan struct{})}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-r.done:
				r.flush()
				return
			case <-t.C:
				r.flush()
			}
		}
	}()
	return r
}

func (r *reporter) Event(step, kind, msg string) {
	if kind == "error" || kind == "warn" {
		msg = r.mask(msg)
	}
	r.mu.Lock()
	r.pending = append(r.pending, protocol.Event{TS: time.Now().UTC(), Step: step, Kind: kind, Message: msg})
	r.mu.Unlock()
}

func (r *reporter) flush() {
	r.mu.Lock()
	evs := r.pending
	r.pending = nil
	r.mu.Unlock()
	if len(evs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := r.api.Do(ctx, "POST", "/api/worker/runs/"+r.runID+"/events", evs, nil); err != nil {
		r.mu.Lock()
		if len(r.pending) < 5000 {
			r.pending = append(evs, r.pending...) // retry next tick
		}
		r.mu.Unlock()
	}
}

// Update records the engine state and forwards it. Terminal updates are
// held back: finalize sends them once, with the failure classification and
// the masked message.
func (r *reporter) Update(u protocol.RunUpdate) error {
	r.mu.Lock()
	r.last = u
	r.mu.Unlock()
	if protocol.Terminal(u.Status) {
		return nil
	}
	return r.send(u)
}

// slotWaitMessage is the run message while it waits for an agent slot.
const slotWaitMessage = "waiting for a free agent slot on this host"

// SlotWait publishes waiting_for=slot while the run waits for a free agent
// slot on this host (on) and restores the last engine state once the wait
// ends (off). r.last is left untouched, so busyRuns and pendingWork keep
// counting the run as busy. Runs not started yet, terminal or already
// waiting on something else are left alone. A failed send never fails the
// run.
func (r *reporter) SlotWait(on bool) {
	r.mu.Lock()
	u := r.last
	r.mu.Unlock()
	if u.Status == "" || protocol.Terminal(u.Status) || u.WaitingFor != "" {
		return
	}
	if on {
		u.WaitingFor = "slot"
		u.Message = slotWaitMessage
	}
	if err := r.send(u); err != nil {
		r.logf(slog.LevelWarn, "agent slot wait update failed", "err", err)
	}
}

func (r *reporter) send(u protocol.RunUpdate) error {
	u.Message = r.mask(u.Message)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := r.api.Do(ctx, "POST", "/api/worker/runs/"+r.runID+"/update", u, nil)
	return err
}

// ProposeQueue opens a queue for the run's task (engine queue.propose step).
func (r *reporter) ProposeQueue(ctx context.Context, snap protocol.QueueSnapshot) (string, error) {
	var out struct {
		ID string `json:"id"`
	}
	_, err := r.api.Do(ctx, "POST", "/api/worker/runs/"+r.runID+"/queue", snap, &out)
	return out.ID, err
}

func (r *reporter) Control(ctx context.Context) (protocol.Control, error) {
	var c protocol.Control
	_, err := r.api.Do(ctx, "GET", "/api/worker/runs/"+r.runID+"/control", nil, &c)
	return c, err
}

// failureInfo classifies a failed run for error reports.
type failureInfo struct{ kind, step, stepType string }

// classify tells unexpected drover errors ("internal": panics,
// tracker/VCS/git errors, invalid agent JSON, templates, corrupt state...)
// from expected failures of the work ("task": CI red, rejection, blocked,
// timeouts, explicit jump to fail, exhausted agent quota). Cancelled/succeeded runs have no kind.
func classify(status string, err error) failureInfo {
	if status != protocol.StatusFailed || err == nil {
		return failureInfo{}
	}
	fi := failureInfo{kind: protocol.FailureInternal}
	// An exhausted agent quota is external, never a drover bug.
	var le *model.OSLabelError
	if engine.IsStepFailure(err) || agent.IsQuota(err) || errors.As(err, &le) {
		fi.kind = protocol.FailureTask
	}
	var se *engine.StepError
	if errors.As(err, &se) {
		fi.step, fi.stepType = se.StepID, se.StepType
	}
	return fi
}

// finalizeAttempts is how many times finalize tries to deliver the terminal
// status. It is higher than resultAttempts: a lost final update leaves the
// run "running" until its lease expires and it is re-run, so finalize keeps
// trying for longer (about 90s of backoff with the default unit).
const finalizeAttempts = 10

// finalize reports a terminal status, retrying so the result is not lost.
// Pending events go first so the control plane sees them with the failure.
// It follows postResult's rules: temporary failures (transport, 5xx, 429)
// are retried with a linear backoff; success, 409 (lease lost, or an earlier
// attempt already stored) and any other 4xx stop at once. It does not stop on
// the worker's shutdown: the run has finished and its status must be sent.
func (r *reporter) finalize(status, msg string, fi failureInfo) {
	r.flush()
	r.mu.Lock()
	u := r.last
	r.mu.Unlock()
	u.Status, u.Message, u.WaitingFor = status, msg, ""
	u.FailureKind, u.ErrorStep, u.ErrorStepType = fi.kind, fi.step, fi.stepType
	unit := r.backoff
	if unit <= 0 {
		unit = defaultResultBackoff
	}
	for i := 0; i < finalizeAttempts; i++ {
		err := r.send(u)
		if err == nil {
			return
		}
		if isConflict(err) {
			r.logf(slog.LevelWarn, "final run update: run no longer leased by this worker", "status", status, "err", err)
			return
		}
		if !temporaryResultErr(err) {
			r.logf(slog.LevelError, "final run update rejected", "status", status, "err", err)
			return
		}
		if i == finalizeAttempts-1 {
			r.logf(slog.LevelError, "final run update failed; giving up", "status", status, "attempts", finalizeAttempts, "err", err)
			return
		}
		r.logf(slog.LevelWarn, "final run update failed; retrying", "status", status, "attempt", i+1, "err", err)
		t := time.NewTimer(time.Duration(i+1) * unit)
		<-t.C
	}
}

func (r *reporter) logf(level slog.Level, msg string, args ...any) {
	if r.log != nil {
		r.log.Log(context.Background(), level, msg, append([]any{"run", r.runID}, args...)...)
	}
}

func (r *reporter) Close() {
	close(r.done)
	r.wg.Wait()
}

// eventSink receives progress lines (run reporter, autopilot log).
type eventSink interface {
	Event(step, kind, msg string)
}

// slotWaiter is an eventSink that shows a wait for a free agent slot on its
// run. The run reporter implements it; autopilot, ingest and close
// sinks do not.
type slotWaiter interface {
	SlotWait(on bool)
}

// slotRunner bounds concurrent agent executions on this host and collects
// quota readings.
type slotRunner struct {
	agent.Runner
	slots   *slotSem
	rep     eventSink
	onUsage func(*model.Usage)
}

func (s *slotRunner) Run(ctx context.Context, req agent.Request, on func(agent.Event)) (*agent.Result, error) {
	if s.onUsage != nil {
		inner := on
		on = func(ev agent.Event) {
			if ev.Kind == "usage" && ev.Usage != nil {
				s.onUsage(ev.Usage)
			}
			if inner != nil {
				inner(ev)
			}
		}
	}
	if !s.slots.tryAcquire() {
		s.rep.Event("", "info", "waiting for a free agent slot on this host")
		if err := s.waitSlot(ctx); err != nil {
			return nil, fmt.Errorf("waiting for a free agent slot: %w", err)
		}
	}
	defer s.slots.release()
	return s.Runner.Run(ctx, req, on)
}

// waitSlot blocks until a slot is held or ctx ends, showing the wait on the
// run meanwhile. The wait is cleared before it returns, so before the agent
// starts. The "on" update is sent aside so that a slow server does not delay
// taking a freed slot; "off" is only sent after it, to keep their order.
func (s *slotRunner) waitSlot(ctx context.Context) error {
	sw, ok := s.rep.(slotWaiter)
	if !ok {
		return s.slots.acquire(ctx)
	}
	shown := make(chan struct{})
	go func() {
		defer close(shown)
		sw.SlotWait(true)
	}()
	err := s.slots.acquire(ctx)
	<-shown
	sw.SlotWait(false)
	return err
}
