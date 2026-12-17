package worker

import (
	"context"
	"log/slog"
	"os"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/buildinfo"
	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/clock"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/hoststats"
	"github.com/joaovescudero/drover/internal/httpapi"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/quota"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/textutil"
	"github.com/joaovescudero/drover/internal/tracker"
	"github.com/joaovescudero/drover/internal/vcs"
)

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
	logins                  map[string]bool
	loginLim                loginLimits
}

type activeRun struct {
	cancel context.CancelFunc
	rep    *reporter
}

func New(cfg *Config, log *slog.Logger) (*Worker, error) {
	api, err := cfg.APIClient()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(secrets.Dir(cfg.DataDir), 0o700); err != nil {
		return nil, err
	}
	return newWorker(cfg, api, log), nil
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
		logins: map[string]bool{}, loginLim: defaultLoginLimits(),
		ingests: leasedJobs{name: "ingest", path: "/api/worker/ingest"},
		closes:  leasedJobs{name: "close", path: "/api/worker/closes"},
		cycles:  leasedJobs{name: "autopilot", path: "/api/worker/autopilot"}}
	w.eff = w.base
	w.errs = newErrTracker(log, w.redactFor)
	w.NewVCS, w.NewTracker, w.QuickAgent, w.runExec = vcs.New, tracker.New, w.agentFor, w.execute
	w.Exec, w.Exit = syscall.Exec, os.Exit
	return w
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
			clock.Sleep(ctx, 2*time.Second)
			continue
		}
		w.mu.Lock()
		n := len(w.active)
		projects := append([]string(nil), w.assigned...)
		w.mu.Unlock()
		free := w.config().Capacity - n
		if free <= 0 || len(projects) == 0 {
			clock.Sleep(ctx, 2*time.Second)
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
				clock.Sleep(ctx, 5*time.Second)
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
			w.syncLogins(ctx, resp.Logins)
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
		clock.Sleep(ctx, w.cfg.HeartbeatInterval)
		if ctx.Err() != nil {
			return
		}
	}
}
