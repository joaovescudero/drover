package worker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/attachments"
	"github.com/joaovescudero/drover/internal/buildinfo"
	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/engine"
	"github.com/joaovescudero/drover/internal/hoststats"
	"github.com/joaovescudero/drover/internal/httpapi"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/quota"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/textutil"
	"github.com/joaovescudero/drover/internal/tracker"
	"github.com/joaovescudero/drover/internal/vcs"
	"github.com/joaovescudero/drover/internal/workspace"

	"gopkg.in/yaml.v3"
)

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

const DefaultDataDir = "~/.drover"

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
	c.DataDir = textutil.ExpandHome(cmp.Or(c.DataDir, DefaultDataDir))
	if !filepath.IsAbs(c.DataDir) {
		c.DataDir = filepath.Join(filepath.Dir(path), c.DataDir)
	}
	return &c, nil
}

type Worker struct {
	NewVCS     func(config.RepoConfig, *secrets.Resolver) (vcs.Provider, error)
	NewTracker func(config.TrackerConfig, *secrets.Resolver) (tracker.Tracker, error)
	QuickAgent func(*config.Bundle) (agent.Runner, string, error)
	Executable string
	Exec       func(argv0 string, argv, env []string) error
	Exit       func(code int)

	cfg  *Config
	api  *client.Client
	log  *slog.Logger
	base protocol.WorkerConfig
	id   string

	secMu   sync.Mutex
	secrets map[string]*secrets.Resolver

	mu                      sync.Mutex
	bundles                 map[string]*config.Bundle
	active                  map[string]*activeRun
	awake                   keepAwake
	intake                  map[string]context.CancelFunc
	assigned                []string
	slots                   *slotSem
	errs                    *errTracker
	eff                     protocol.WorkerConfig
	extras                  agent.Extras
	stats                   *hoststats.Sampler
	usage                   map[string]*model.Usage
	quota                   map[string]*quota.State
	quotaSubs               map[string]string
	probes                  map[string]time.Time
	pinging                 map[string]bool
	pingResults             map[string]protocol.PingResult
	runExec                 func(context.Context, *protocol.Run, *model.Task, *reporter) (string, error)
	ingests, closes, cycles leasedJobs
	queues                  map[string][]protocol.QueueTarget
	upd                     *updater
	stopLoops               context.CancelFunc
	leaseCancel             context.CancelFunc
}

type activeRun struct {
	cancel context.CancelFunc
	rep    *reporter
}

func New(cfg *Config, log *slog.Logger) (*Worker, error) {
	api, err := cfg.client()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(secrets.Dir(cfg.DataDir), 0o700); err != nil {
		return nil, err
	}
	return newWorker(cfg, api, log), nil
}

func (c *Config) client() (*client.Client, error) {
	tok, err := secrets.ResolveRef(c.Token)
	if err != nil || tok == "" {
		return nil, fmt.Errorf("worker token: %v", err)
	}
	return client.New(c.Server, tok), nil
}

func ProjectBundle(ctx context.Context, cfg *Config, project string) (*config.Bundle, error) {
	api, err := cfg.client()
	if err != nil {
		return nil, err
	}
	files, err := bundleFiles(ctx, api, project)
	if err != nil {
		return nil, err
	}
	return config.BundleFromFiles(files)
}

func bundleFiles(ctx context.Context, api *client.Client, project string) (map[string]string, error) {
	var raw protocol.BundleResponse
	_, err := api.Do(ctx, "GET", client.Pathf("/api/worker/bundle/%s", project), nil, &raw)
	return raw.Files, err
}

func newWorker(cfg *Config, api *client.Client, log *slog.Logger) *Worker {
	if cfg.Capacity <= 0 {
		cfg.Capacity = 10
	}
	if cfg.AgentSlots <= 0 {
		cfg.AgentSlots = 2
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = protocol.HeartbeatInterval
	}
	if cfg.ResultBackoff <= 0 {
		cfg.ResultBackoff = defaultResultBackoff
	}
	w := &Worker{cfg: cfg, api: api, log: log, base: baseConfig(cfg),
		secrets: map[string]*secrets.Resolver{}, bundles: map[string]*config.Bundle{}, active: map[string]*activeRun{}, intake: map[string]context.CancelFunc{},
		slots: newSlotSem(cfg.AgentSlots), stats: &hoststats.Sampler{DiskPath: cfg.DataDir}, usage: map[string]*model.Usage{},
		probes: map[string]time.Time{}, pinging: map[string]bool{}, pingResults: map[string]protocol.PingResult{},
		ingests: leasedJobs{name: "ingest", path: "/api/worker/ingest"},
		closes:  leasedJobs{name: "close", path: "/api/worker/closes"},
		cycles:  leasedJobs{name: "autopilot", path: "/api/worker/autopilot"}}
	w.eff = w.base
	w.errs = newErrTracker(log, w.redactFor)
	return w
}

func (w *Worker) redactFor(project, msg string) string {
	if project != "" {
		if sec, err := w.redactor(project); err != nil {
			msg = fmt.Sprintf("[message withheld: the secrets of project %s, needed to redact it, could not be loaded: %v]", project, err)
		} else {
			msg = sec.Redact(msg)
		}
	}
	return w.redactToken(msg)
}

func (w *Worker) redactor(project string) (*secrets.Resolver, error) {
	w.secMu.Lock()
	sec := w.secrets[project]
	w.secMu.Unlock()
	if sec != nil {
		return sec, nil
	}
	return w.loadSecrets(project)
}

func (w *Worker) loadSecrets(project string) (*secrets.Resolver, error) {
	sec, err := secrets.Load(w.cfg.DataDir, project)
	if err != nil {
		return nil, err
	}
	w.secMu.Lock()
	w.secrets[project] = sec
	w.secMu.Unlock()
	return sec, nil
}

func (w *Worker) redactToken(msg string) string {
	return secrets.RedactAuthorization(secrets.Mask(msg, w.api.Token))
}

func (w *Worker) Run(parent context.Context) error {
	ctx, stop := context.WithCancel(parent)
	defer stop()
	w.mu.Lock()
	w.stopLoops = stop
	w.mu.Unlock()
	w.upd = newUpdater(w)
	w.log.Info("worker starting", "server", w.cfg.Server, "data", w.cfg.DataDir, "capacity", w.cfg.Capacity,
		"version", buildinfo.Version(), "sha256", textutil.ShortSHA(w.upd.sha()))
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
		free := w.config().Capacity - n
		if free <= 0 || len(projects) == 0 {
			sleep(ctx, 2*time.Second)
			continue
		}
		var lr protocol.LeaseResponse
		lctx, lcancel := context.WithCancel(ctx)
		w.mu.Lock()
		w.leaseCancel = lcancel
		w.mu.Unlock()
		got, err := w.api.Do(lctx, "POST", "/api/worker/lease", protocol.LeaseRequest{Projects: projects, OS: workerOS}, &lr)
		lcancel()
		if err != nil {
			if lctx.Err() != nil && ctx.Err() == nil {
				continue
			}
			if ctx.Err() == nil {
				w.log.Warn("lease failed", "err", err)
				if !httpapi.IsNetwork(err) {
					w.errs.failErr("lease", "", "lease failed: ", err)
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

func (w *Worker) heartbeatLoop(ctx context.Context) {
	host, _ := os.Hostname()
	started := time.Now()
	for {
		var resp protocol.HeartbeatResponse
		wl, cfg := w.workload(), w.config()
		stats := w.stats.Latest()
		if stats != nil {
			stats.AgentsBusy = wl.slots
			stats.Uptime = int64(time.Since(started).Seconds())
		}
		pings := w.takePingResults()
		_, err := w.api.Do(ctx, "POST", "/api/worker/heartbeat", protocol.HeartbeatRequest{
			Hostname: host, Projects: cfg.Projects, ActiveRuns: wl.runs, Capacity: cfg.Capacity, Version: buildinfo.Version(),
			Usage: w.usageSnapshot(), AutopilotCycles: wl.cycles, ActiveIngests: wl.ingests, ActiveCloses: wl.closes,
			Stats: stats, Config: &cfg, Base: &w.base,
			OS: workerOS, Arch: runtime.GOARCH, BinarySHA256: w.upd.sha(), Update: w.upd.status(),
			Pings: pings,
		}, &resp)
		if err != nil {
			w.restorePingResults(pings)
			if ctx.Err() != nil {
				return
			}
			w.log.Warn("heartbeat failed", "err", err)
			w.errs.failErr("heartbeat", "", "heartbeat failed: ", err)
		} else {
			w.errs.ok("heartbeat", "")
			w.mu.Lock()
			w.id = resp.Worker
			w.mu.Unlock()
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
				if r, ok := w.active[id]; ok {
					w.log.Info("cancelling run", "run", id)
					r.cancel()
				}
				w.mu.Unlock()
			}
		}
		if keepAwakeOS && w.config().KeepAwake {
			w.awake.set(w.workload().busyRuns > 0, w.log)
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
			files, err := bundleFiles(ctx, w.api, p)
			if err != nil {
				w.log.Error("fetch bundle", "project", p, "err", err)
				if ctx.Err() == nil {
					w.errs.fail("bundle", p, "fetch bundle: "+err.Error())
				}
				continue
			}
			b, err := config.BundleFromFiles(files)
			if err != nil {
				w.log.Error("invalid bundle", "project", p, "err", err)
				w.errs.fail("bundle", p, w.invalidBundleMsg(err, update))
				continue
			}
			w.errs.ok("bundle", p)
			layout := workspace.NewLayout(w.cfg.DataDir, p)
			if err := layout.Ensure(&b.Project); err != nil {
				w.log.Error("prepare project dirs", "project", p, "err", err)
				w.errs.fail("prepare_dirs", p, "prepare project dirs: "+err.Error())
				continue
			}
			w.errs.ok("prepare_dirs", p)
			w.mu.Lock()
			w.bundles[p] = b
			w.mu.Unlock()
			w.secMu.Lock()
			delete(w.secrets, p)
			w.secMu.Unlock()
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
	if config.IsUnknownFieldErr(err) && self != "" && update != nil && update.SHA256 != "" && update.SHA256 != self {
		return fmt.Sprintf("invalid bundle: outdated worker (version %s); update the binary: %s", buildinfo.Version(), err)
	}
	return "invalid bundle: " + err.Error()
}

func (w *Worker) newTracker(cfg config.TrackerConfig, sec *secrets.Resolver) (tracker.Tracker, error) {
	if w.NewTracker != nil {
		return w.NewTracker(cfg, sec)
	}
	return tracker.New(cfg, sec)
}

func (w *Worker) newVCS(cfg config.RepoConfig, sec *secrets.Resolver) (vcs.Provider, error) {
	if w.NewVCS != nil {
		return w.NewVCS(cfg, sec)
	}
	return vcs.New(cfg, sec)
}

func (w *Worker) bundle(p string) *config.Bundle {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.bundles[p]
}

func (w *Worker) projectSecrets(b *config.Bundle) (*secrets.Resolver, error) {
	return w.loadSecrets(b.Project.ID)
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
				w.errs.failErr("intake", project, "intake poll failed: ", err)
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
	var res protocol.IntakeResponse
	if _, err := w.api.Do(ctx, "POST", "/api/worker/intake", protocol.IntakeRequest{Project: b.Project.ID, Tasks: tasks}, &res); err != nil {
		return err
	}
	if res.Created > 0 {
		w.log.Info("intake created runs", "project", b.Project.ID, "n", res.Created)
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
	rel, ok := tr.(tracker.Relations)
	if !ok {
		return fmt.Errorf("queues: tracker %T cannot read sub-tasks", tr)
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
		if _, err := w.api.Do(ctx, "POST", client.Pathf("/api/worker/queues/%s/snapshot", t.ID), snap, nil); err != nil {
			errs = append(errs, fmt.Errorf("queue %s: %w", t.ID, err))
		}
	}
	return errors.Join(errs...)
}

func (w *Worker) triggerIngest(ctx context.Context) {
	w.startPass(ctx, &w.ingests, "", w.processIngest)
}

func (w *Worker) processIngest(ctx context.Context) {
	var items []protocol.Ingest
	if !w.claim(ctx, &w.ingests, "", &items) {
		return
	}
	for _, in := range items {
		w.ingests.held.add(in.ID)
	}
	for _, in := range items {
		w.processIngestItem(ctx, in)
	}
}

func (w *Worker) processIngestItem(ctx context.Context, in protocol.Ingest) {
	var b *config.Bundle
	res := protocol.IngestResult{}
	err := w.work(ctx, &w.ingests, in.ID, in.Project, func() (any, []any) {
		b = w.bundle(in.Project)
		if b == nil {
			res.Error = "project config not loaded on worker"
		} else {
			in.Title, res.Calls = w.ingestTitle(ctx, b, in)
			if createsExternalTask(b) && !w.stillClaimed(ctx, in) {
				w.log.Warn("ingest claim lost before create", "ingest", in.ID, "project", in.Project)
				return nil, nil
			}
			if t, err := w.createTask(ctx, b, in); err != nil {
				res.Error = w.redactFor(in.Project, err.Error())
			} else {
				res.Task = &t
			}
		}
		return res, []any{"task", taskKey(res), "result_err", res.Error}
	})
	if client.IsConflict(err) && res.Task != nil && !res.Task.Internal {
		w.compensateOrphan(b, in, *res.Task)
	}
}

func taskKey(r protocol.IngestResult) string {
	if r.Task == nil {
		return ""
	}
	return r.Task.Key
}

func createsExternalTask(b *config.Bundle) bool {
	return b.Project.HasTracker() && b.Project.ExternalWrites.Allow(config.WriteTaskCreate)
}

func (w *Worker) stillClaimed(ctx context.Context, in protocol.Ingest) bool {
	rctx, cancel := context.WithTimeout(ctx, resultTimeout)
	defer cancel()
	_, err := w.api.Do(rctx, "POST", client.Pathf("/api/worker/ingest/%s/renew", in.ID), nil, nil)
	return !client.IsConflict(err)
}

const orphanComment = "This task was created by drover ingest %s, but the ingest was completed elsewhere. It is a duplicate and has been closed automatically."

func (w *Worker) compensateOrphan(b *config.Bundle, in protocol.Ingest, t model.Task) {
	w.log.Warn("ingest orphan task", "ingest", in.ID, "project", in.Project, "task", t.Key)
	w.errs.event(protocol.ProcessError{Kind: protocol.ProcessErrorIngest, Project: in.Project, Op: "orphan_task", IngestID: in.ID,
		Message: fmt.Sprintf("ingest %s: claim lost after creating tracker task %s, which is an untracked duplicate", in.ID, t.Key)})
	ctx, cancel := context.WithTimeout(context.Background(), resultTimeout)
	defer cancel()
	warn := func(msg string, err error) {
		w.log.Warn("ingest orphan: "+msg, "ingest", in.ID, "task", t.Key, "err", w.redactFor(in.Project, err.Error()))
	}
	tr, err := w.ingestTracker(b, "ingest orphan kept internal")
	if err != nil {
		warn("tracker unavailable", err)
		return
	}
	if err := tr.Comment(ctx, t.Key, fmt.Sprintf(orphanComment, in.ID)); err != nil {
		warn("comment failed", err)
	}
	to := strings.TrimSpace(b.Project.Tracker.Transitions[config.TransitionClosed])
	if to == "" {
		w.log.Info("ingest orphan: no `closed` transition configured; task status left as is", "ingest", in.ID, "task", t.Key)
		return
	}
	if err := tr.Transition(ctx, t.Key, to); err != nil {
		warn("transition failed", err)
	}
}

func (w *Worker) ingestTracker(b *config.Bundle, recMsg string) (tracker.Tracker, error) {
	sec, err := w.projectSecrets(b)
	if err != nil {
		return nil, err
	}
	base, err := w.newTracker(b.Project.Tracker, sec)
	if err != nil {
		return nil, err
	}
	return tracker.Guard(base, b.Project.ExternalWrites, func(kind, what, content string) {
		w.log.Info(recMsg, "project", b.Project.ID, "kind", kind, "what", what)
	}), nil
}

func (w *Worker) createTask(ctx context.Context, b *config.Bundle, in protocol.Ingest) (model.Task, error) {
	tr, err := w.ingestTracker(b, "ingest kept internal")
	if err != nil {
		return model.Task{}, err
	}
	desc := in.Briefing + "\n\n---\n_Briefing added via drover ingest (" + in.ID + "). It will be refined before implementation._"
	draft := model.TaskDraft{Title: in.Title, Description: desc, Labels: textutil.MergeUnique(b.Project.Tracker.Create.Labels, in.Labels),
		Warn: func(msg string) { w.log.Warn("ingest", "project", b.Project.ID, "ingest", in.ID, "msg", msg) }}
	if ids := attachments.IDs(in.Briefing); len(ids) > 0 {
		layout := workspace.NewLayout(w.cfg.DataDir, b.Project.ID)
		dir := layout.IngestTmp(in.ID)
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
	t, err := tr.Create(ctx, draft)
	if errors.Is(err, tracker.ErrKeptInternal) {
		return model.Task{Key: in.InternalKey, Title: in.Title, Description: in.Briefing,
			Labels: draft.Labels, Status: "internal", Internal: true}, nil
	}
	return t, err
}

func (w *Worker) fetcher() attachments.Fetcher { return apiFetcher{w.api} }

type apiFetcher struct{ api *client.Client }

func (f apiFetcher) Fetch(ctx context.Context, id string) (string, string, []byte, error) {
	data, h, err := f.api.GetRaw(ctx, client.Pathf("/api/worker/attachments/%s", id), attachments.MaxSize)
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
	ar := &activeRun{cancel: cancel}
	w.active[run.ID] = ar
	w.mu.Unlock()
	go func() {
		defer func() {
			cancel()
			w.mu.Lock()
			delete(w.active, run.ID)
			w.mu.Unlock()
		}()
		rep := newReporter(w.api, run.ID, w.redactToken, w.log, w.cfg.ResultBackoff)
		defer rep.Close()
		w.mu.Lock()
		ar.rep = rep
		w.mu.Unlock()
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
			rep.Event("", protocol.EventError, msg)
		}
		if status == model.StatusCancelled {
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

func (w *Worker) execute(ctx context.Context, run *protocol.Run, task *model.Task, rep *reporter) (status string, err error) {
	defer func() {
		if r := recover(); r != nil {
			status, err = model.StatusFailed, fmt.Errorf("panic: %v", r)
		}
	}()
	b := w.bundle(run.Project)
	if b == nil {
		return model.StatusFailed, fmt.Errorf("project %s config not loaded on this worker", run.Project)
	}
	sec, layout, env, err := w.projectDeps(b)
	if err != nil {
		return model.StatusFailed, err
	}
	rep.setRedact(func(s string) string { return w.redactToken(sec.Redact(s)) })
	tr, err := w.newTracker(b.Project.Tracker, sec)
	if err != nil {
		return model.StatusFailed, err
	}
	extras := w.hostExtras()
	runner, err := w.newAgent(&b.Project, layout, env, sec, extras, rep, nil)
	if err != nil {
		return model.StatusFailed, err
	}
	st, err := engine.LoadState(run.State)
	if err != nil {
		return model.StatusFailed, fmt.Errorf("corrupt run state: %w", err)
	}
	if st == nil {
		var t model.Task
		if task != nil {
			t = *task
		}
		if t.Key == "" {
			t.Key = run.TaskKey
		}
		st = engine.NewState(t, run.Repo)
	}
	if run.Repo != "" {
		st.Repo = run.Repo
	}
	if !st.Task.IsInternal() {
		if fresh, err := tr.Get(ctx, st.Task.Key); err == nil {
			st.RefreshTask(fresh)
		} else {
			rep.Event("", protocol.EventWarn, "could not refresh task from tracker: "+err.Error())
		}
	}
	if err := w.checkRunOS(ctx, run, st.Task.Labels, rep); err != nil {
		return model.StatusFailed, err
	}
	st.ResetForRetry(run.StartStep)
	wf := b.WorkflowFor(st.Repo)
	if wf == nil {
		return model.StatusFailed, errors.New("no workflow")
	}
	w.mu.Lock()
	id := w.id
	w.mu.Unlock()
	rep.Event("", protocol.EventInfo, fmt.Sprintf("executing workflow %s (config %s) on %s", wf.Name, b.Version, id))
	eng := &engine.Engine{
		RunID: run.ID, Worker: id, Bundle: b, Workflow: wf, State: st,
		Layout: layout, Env: env, Secrets: sec, Tracker: tr, Agent: runner, Reporter: rep, HostExtras: extras,
		Attachments: w.fetcher(), NewVCS: w.newVCS, QuotaGate: w.quotaGate(run.Project),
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
	path := client.Pathf("/api/worker/runs/%s/requeue-os", run.ID)
	if requeue {
		rep.flush()
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, err = w.api.Do(cctx, "POST", path, protocol.RequeueOSRequest{RequiresOS: goos, Requeue: &requeue}, nil)
	if !requeue {
		if err != nil {
			rep.Event("", protocol.EventWarn, "could not record the os: requirement on the run: "+err.Error())
		}
		return nil
	}
	if err != nil {
		w.log.Warn("requeue for another OS failed", "run", run.ID, "err", err)
	}
	return fmt.Errorf("%w (requires %s, worker is %s)", errRequeuedOS, goos, workerOS)
}

const maxPendingEvents = 5000

type reporter struct {
	api     *client.Client
	runID   string
	log     *slog.Logger
	backoff time.Duration

	mu      sync.Mutex
	pending []protocol.Event
	last    protocol.RunUpdate
	done    chan struct{}
	wg      sync.WaitGroup
	redact  func(string) string
}

func newReporter(api *client.Client, runID string, redact func(string) string, log *slog.Logger, backoff time.Duration) *reporter {
	r := &reporter{api: api, runID: runID, redact: redact, log: log, backoff: backoff, done: make(chan struct{})}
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

func (r *reporter) setRedact(f func(string) string) {
	r.mu.Lock()
	r.redact = f
	r.mu.Unlock()
}

func (r *reporter) mask(s string) string {
	r.mu.Lock()
	f := r.redact
	r.mu.Unlock()
	return f(s)
}

func (r *reporter) parked() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last.WaitingFor != ""
}

func (r *reporter) path(what string) string {
	return client.Pathf("/api/worker/runs/%s/%s", r.runID, what)
}

func (r *reporter) Event(step, kind, msg string) {
	if kind == protocol.EventError || kind == protocol.EventWarn {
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
	if _, err := r.api.Do(ctx, "POST", r.path("events"), evs, nil); err != nil {
		r.mu.Lock()
		keep := len(r.pending) < maxPendingEvents
		if keep {
			r.pending = append(evs, r.pending...)
		}
		r.mu.Unlock()
		if !keep {
			r.log.Warn("run events dropped: the control plane is unreachable and too many are pending", "run", r.runID, "dropped", len(evs), "err", err)
		}
	}
}

func (r *reporter) Update(u protocol.RunUpdate) error {
	r.mu.Lock()
	r.last = u
	r.mu.Unlock()
	if model.Terminal(u.Status) {
		return nil
	}
	return r.send(u)
}

func (r *reporter) SlotWait(on bool) {
	r.mu.Lock()
	u := r.last
	r.mu.Unlock()
	if u.Status == "" || model.Terminal(u.Status) || u.WaitingFor != "" {
		return
	}
	if on {
		u.WaitingFor = protocol.WaitingSlot
		u.Message = slotWaitMessage
	}
	if err := r.send(u); err != nil {
		r.log.Warn("agent slot wait update failed", "run", r.runID, "err", err)
	}
}

func (r *reporter) send(u protocol.RunUpdate) error {
	u.Message = r.mask(u.Message)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := r.api.Do(ctx, "POST", r.path("update"), u, nil)
	return err
}

func (r *reporter) ProposeQueue(ctx context.Context, snap protocol.QueueSnapshot) (string, error) {
	var out protocol.IDResponse
	_, err := r.api.Do(ctx, "POST", r.path("queue"), snap, &out)
	return out.ID, err
}

func (r *reporter) Control(ctx context.Context) (protocol.Control, error) {
	var c protocol.Control
	_, err := r.api.Do(ctx, "GET", r.path("control"), nil, &c)
	return c, err
}

type failureInfo struct{ kind, step, stepType string }

func classify(status string, err error) failureInfo {
	if status != model.StatusFailed || err == nil {
		return failureInfo{}
	}
	fi := failureInfo{kind: protocol.FailureInternal}
	var le *model.OSLabelError
	if engine.IsStepFailure(err) || errors.As(err, &le) {
		fi.kind = protocol.FailureTask
	}
	var se *engine.StepError
	if errors.As(err, &se) {
		fi.step, fi.stepType = se.StepID, se.StepType
	}
	return fi
}

func (r *reporter) finalize(status, msg string, fi failureInfo) {
	r.flush()
	r.mu.Lock()
	u := r.last
	r.mu.Unlock()
	u.Status, u.Message, u.WaitingFor = status, r.mask(msg), ""
	u.FailureKind, u.ErrorStep, u.ErrorStepType = fi.kind, fi.step, fi.stepType
	err := deliver(context.Background(), r.api, r.log, r.path("update"), u, finalizeAttempts, r.backoff)
	switch {
	case err == nil:
	case client.IsConflict(err):
		r.log.Warn("final run update: run no longer leased by this worker", "run", r.runID, "status", status, "err", err)
	default:
		r.log.Error("final run update failed", "run", r.runID, "status", status, "err", err)
	}
}

func (r *reporter) Close() {
	close(r.done)
	r.wg.Wait()
}
