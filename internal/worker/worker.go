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

var Version = "dev"

type Config struct {
	Server            string        `yaml:"server"`
	Token             string        `yaml:"token"` // ref: osenv:X | file:/path
	Name              string        `yaml:"name"`
	DataDir           string        `yaml:"data_dir"`
	Projects          []string      `yaml:"projects"`
	Capacity          int           `yaml:"capacity"`
	AgentSlots        int           `yaml:"agent_slots"`
	KeepAwake         *bool         `yaml:"keep_awake"`
	AutoUpdate        *bool         `yaml:"auto_update"`
	CleanupWorkspaces *bool         `yaml:"cleanup_workspaces"`
	HeartbeatInterval time.Duration `yaml:"-"`
	ResultBackoff     time.Duration `yaml:"-"`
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
	NewVCS     func(config.RepoConfig, *secrets.Resolver) (vcs.Provider, error)
	NewTracker func(config.TrackerConfig, *secrets.Resolver) (tracker.Tracker, error)
	TitleAgent func(*config.Bundle) (agent.Runner, string, error)
	Executable string
	Exec       func(argv0 string, argv, env []string) error
	Exit       func(code int)

	cfg *Config
	api *client.Client
	log *slog.Logger

	mu          sync.Mutex
	bundles     map[string]*config.Bundle
	active      map[string]context.CancelFunc
	reps        map[string]*reporter
	awake       keepAwake
	intake      map[string]context.CancelFunc
	assigned    []string
	slots       *slotSem
	errs        *errTracker
	settings    protocol.WorkerSettings
	stats       *hoststats.Sampler
	cycles      map[string]string
	usage       map[string]*model.Usage
	quota       map[string]*quota.State
	quotaSubs   map[string]string
	probes      map[string]time.Time
	pinging     map[string]bool
	pingResults map[string]protocol.PingResult
	runExec     func(context.Context, *protocol.Run, json.RawMessage, *reporter) (string, error)
	pingRunner  func(*config.Bundle) (agent.Runner, string, error)
	ingesting   map[string]bool
	ingestBusy  atomic.Bool
	closing     map[string]bool
	closeBusy   atomic.Bool
	queues      map[string][]protocol.QueueTarget
	upd         *updater
	stopLoops   context.CancelFunc
	leaseCancel context.CancelFunc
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

func transportError(err error) bool {
	var ue *url.Error
	return errors.As(err, &ue)
}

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
		lctx, lcancel := context.WithCancel(ctx)
		w.mu.Lock()
		w.leaseCancel = lcancel
		w.mu.Unlock()
		got, err := w.api.Do(lctx, "POST", "/api/worker/lease", protocol.LeaseRequest{Projects: projects, OS: runtime.GOOS}, &lr)
		lcancel()
		if err != nil {
			if lctx.Err() != nil && ctx.Err() == nil {
				continue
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
			w.errs.flush(ctx, w.api)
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

func (w *Worker) invalidBundleMsg(err error, update *protocol.WorkerUpdate) string {
	self := w.upd.sha()
	if isUnknownFieldErr(err) && self != "" && update != nil && update.SHA256 != "" && update.SHA256 != self {
		return fmt.Sprintf("invalid bundle: outdated worker (version %s); update the binary: %s", Version, err)
	}
	return "invalid bundle: " + err.Error()
}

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

func (w *Worker) projectSecrets(b *config.Bundle) (*secrets.Resolver, error) {
	return secrets.Load(filepath.Join(w.cfg.DataDir, "secrets"), b.Project.ID)
}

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

func (w *Worker) syncIntake(ctx context.Context, owned []string) {
	if w.draining() {
		owned = nil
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
		w.setIngesting(in.ID, true)
	}
	for _, in := range items {
		w.processIngestItem(ctx, in)
	}
}

func (w *Worker) processIngestItem(ctx context.Context, in protocol.Ingest) {
	w.setIngesting(in.ID, true)
	defer w.setIngesting(in.ID, false)
	res := protocol.IngestResult{}
	b := w.bundle(in.Project)
	if b == nil {
		res.Error = "project config not loaded on worker"
	} else {
		in.Title, res.Calls = w.ingestTitle(ctx, b, in)
		if w.createsExternalTask(b) && !w.stillClaimed(ctx, in) {
			w.log.Warn("ingest claim lost before create", "ingest", in.ID, "project", in.Project)
			return
		}
		if t, err := w.createTask(ctx, b, in); err != nil {
			res.Error = w.redactFor(in.Project, err.Error())
		} else {
			res.Task = &t
		}
	}
	if err := w.postResult(ctx, "/api/worker/ingest/"+in.ID+"/result", res); err != nil {
		if isConflict(err) {
			w.log.Warn("ingest claim lost", "ingest", in.ID, "project", in.Project, "task", taskKey(res), "err", err)
			if res.Task != nil && !res.Task.Internal {
				w.compensateOrphan(b, in, *res.Task)
			}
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

func (w *Worker) createsExternalTask(b *config.Bundle) bool {
	t := b.Project.Tracker.Type
	return b.Project.ExternalWrites.Allow(config.WriteTaskCreate) && t != "" && t != "none"
}

func (w *Worker) stillClaimed(ctx context.Context, in protocol.Ingest) bool {
	rctx, cancel := context.WithTimeout(ctx, resultTimeout)
	defer cancel()
	_, err := w.api.Do(rctx, "POST", "/api/worker/ingest/"+url.PathEscape(in.ID)+"/renew", nil, nil)
	return err == nil || !isConflict(err)
}

const orphanComment = "This task was created by drover ingest %s, but the ingest was completed elsewhere. It is a duplicate and has been closed automatically."

func (w *Worker) compensateOrphan(b *config.Bundle, in protocol.Ingest, t model.Task) {
	w.log.Warn("ingest orphan task", "ingest", in.ID, "project", in.Project, "task", t.Key)
	w.errs.event(protocol.ProcessError{Kind: protocol.ProcessErrorIngest, Project: in.Project, Op: "orphan_task", IngestID: in.ID,
		Message: fmt.Sprintf("ingest %s: claim lost after creating tracker task %s, which is an untracked duplicate", in.ID, t.Key)})
	ctx, cancel := context.WithTimeout(context.Background(), resultTimeout)
	defer cancel()
	tr, err := w.ingestTracker(b, "ingest orphan kept internal")
	if err != nil {
		w.log.Warn("ingest orphan: tracker unavailable", "ingest", in.ID, "task", t.Key, "err", w.redactFor(in.Project, err.Error()))
		return
	}
	if err := tr.Comment(ctx, t.Key, fmt.Sprintf(orphanComment, in.ID)); err != nil {
		w.log.Warn("ingest orphan: comment failed", "ingest", in.ID, "task", t.Key, "err", w.redactFor(in.Project, err.Error()))
	}
	to := strings.TrimSpace(b.Project.Tracker.Transitions["closed"])
	if to == "" {
		w.log.Info("ingest orphan: no `closed` transition configured; task status left as is", "ingest", in.ID, "task", t.Key)
		return
	}
	if err := tr.Transition(ctx, t.Key, to); err != nil {
		w.log.Warn("ingest orphan: transition failed", "ingest", in.ID, "task", t.Key, "err", w.redactFor(in.Project, err.Error()))
	}
}

func (w *Worker) ingestTracker(b *config.Bundle, recMsg string) (tracker.Tracker, error) {
	pol := b.Project.ExternalWrites
	sec, err := w.projectSecrets(b)
	if err != nil {
		return nil, err
	}
	tcfg := b.Project.Tracker
	if !pol.Allow(config.WriteTaskLabels) {
		tcfg.Create.Labels = nil
	}
	base, err := w.newTracker(tcfg, sec)
	if err != nil {
		return nil, err
	}
	return tracker.Guard(base, tcfg, pol, func(kind, what, content string) {
		w.log.Info(recMsg, "project", b.Project.ID, "kind", kind, "what", what)
	}), nil
}

func (w *Worker) createTask(ctx context.Context, b *config.Bundle, in protocol.Ingest) (model.Task, error) {
	if !b.Project.ExternalWrites.Allow(config.WriteTaskCreate) {
		key := in.ID
		if i := strings.LastIndex(key, "-"); i >= 0 && len(key)-i > 7 {
			key = key[i+1 : i+7]
		}
		return model.Task{Key: "IN-" + strings.ToUpper(key), Title: in.Title, Description: in.Briefing,
			Labels: in.Labels, Status: "internal", Internal: true}, nil
	}
	tr, err := w.ingestTracker(b, "ingest kept internal")
	if err != nil {
		return model.Task{}, err
	}
	desc := in.Briefing + "\n\n---\n_Briefing added via drover ingest (" + in.ID + "). It will be refined before implementation._"
	draft := model.TaskDraft{Title: in.Title, Description: desc, Labels: in.Labels,
		Warn: func(msg string) { w.log.Warn("ingest", "project", b.Project.ID, "ingest", in.ID, "msg", msg) }}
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

func (w *Worker) startRun(ctx context.Context, lr protocol.LeaseResponse) {
	run := lr.Run
	rctx, cancel := context.WithCancel(ctx)
	w.mu.Lock()
	if _, busy := w.active[run.ID]; busy {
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
			w.log.Info("run requires another OS; requeued", "run", run.ID, "project", run.Project, "err", err)
			return
		}
		if ctx.Err() != nil {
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
	if st.Task.Internal {
	} else if fresh, err := tr.Get(ctx, st.Task.Key); err == nil {
		st.RefreshTask(fresh)
	} else {
		rep.Event("", "warn", "could not refresh task from tracker: "+err.Error())
	}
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

var errRequeuedOS = errors.New("run requires another OS; requeued")

var workerOS = runtime.GOOS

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
		w.log.Warn("requeue for another OS failed", "run", run.ID, "err", err)
	}
	return fmt.Errorf("%w (requires %s, worker is %s)", errRequeuedOS, goos, workerOS)
}

type reporter struct {
	api   *client.Client
	runID string

	mu      sync.Mutex
	pending []protocol.Event
	last    protocol.RunUpdate
	done    chan struct{}
	wg      sync.WaitGroup
	redact  func(string) string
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
			r.pending = append(evs, r.pending...)
		}
		r.mu.Unlock()
	}
}

func (r *reporter) Update(u protocol.RunUpdate) error {
	r.mu.Lock()
	r.last = u
	r.mu.Unlock()
	if protocol.Terminal(u.Status) {
		return nil
	}
	return r.send(u)
}

const slotWaitMessage = "waiting for a free agent slot on this host"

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

type failureInfo struct{ kind, step, stepType string }

func classify(status string, err error) failureInfo {
	if status != protocol.StatusFailed || err == nil {
		return failureInfo{}
	}
	fi := failureInfo{kind: protocol.FailureInternal}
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

const finalizeAttempts = 10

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

type eventSink interface {
	Event(step, kind, msg string)
}

type slotWaiter interface {
	SlotWait(on bool)
}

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
