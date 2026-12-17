package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/store"
)

type Server struct {
	cfg     *Config
	store   *store.Store
	log     *slog.Logger
	admin   string
	workers map[string]string
	creds   *secrets.Resolver
	opts    options

	mu       sync.RWMutex
	projects map[string]projectEntry
	reloadMu sync.Mutex

	src        *sourceManager
	projGen    atomic.Int64
	projSig    string
	conflicts  graceReports[string]
	feeReports graceReports[reportKey]
	configErrs graceReports[reportKey]

	hist workerHistory

	bins binaryIndex

	reports *ErrorReportsConfig

	qcMu sync.Mutex
	qc   map[string]quotaCacheEntry

	hub      *hub
	stopping chan struct{}
	stopOnce sync.Once

	offlineMu      sync.Mutex
	offlineChecked time.Time

	lastDeviceSweep time.Time
	lastLAExpire    time.Time

	push *pusher

	paired    pairedTokens
	pairLimit *rateLimiter
}

type options struct {
	now       func() time.Time
	leaseWait time.Duration

	syncReports      bool
	onReport         func(errorReport)
	afterProjectsFor func()
	pushDone         func(pushJob)
}

func defaultOptions() options {
	return options{now: time.Now, leaseWait: protocol.LeaseLongPoll}
}

func New(cfg *Config, log *slog.Logger) (*Server, error) {
	admin, workers, err := resolveTokens(cfg)
	if err != nil {
		return nil, err
	}
	pusher, err := setupPush(cfg)
	if err != nil {
		return nil, err
	}
	src, err := newSourceManager(cfg)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	creds := map[string]string{"admin_token": admin}
	for tok, id := range workers {
		creds["worker "+id] = tok
	}
	opts := defaultOptions()
	s := &Server{cfg: cfg, log: log, admin: admin, workers: workers, creds: secrets.NewStatic("server", creds), opts: opts,
		projects: map[string]projectEntry{}, push: pusher, pairLimit: newRateLimiter(pairRateLimit, pairRateWindow), hub: newHub(), stopping: make(chan struct{}), offlineChecked: opts.now(), src: src,
		conflicts: newGraceReports[string](), feeReports: newGraceReports[reportKey](), configErrs: newGraceReports[reportKey]()}
	st, err := store.Open(filepath.Join(cfg.DataDir, "drover.db"), store.Options{Now: func() time.Time { return s.opts.now() }, OnChange: s.hub.Notify})
	if err != nil {
		return nil, err
	}
	s.store = st
	binDir := DefaultWorkerBinariesDir
	if cfg.WorkerBinariesDir != nil {
		binDir = *cfg.WorkerBinariesDir
	}
	s.bins = loadBinaries(binDir, log)
	if err := s.loadPairedTokens(); err != nil {
		st.Close()
		return nil, fmt.Errorf("load paired worker tokens: %w", err)
	}
	s.bootSource()
	pending := s.loadProjects()
	s.setupErrorReports()
	for _, r := range pending {
		s.report(r)
	}
	if s.push != nil {
		s.startPush()
		s.log.Info("push enabled (APNs)", "bundle_id", cfg.Push.APNs.BundleID, "key_id", cfg.Push.APNs.KeyID)
	}
	return s, nil
}

func (s *Server) version() string {
	if s.cfg.Version == "" {
		return "dev"
	}
	return s.cfg.Version
}

func (s *Server) Run(ctx context.Context) error {
	go s.loop(ctx)
	if s.src != nil {
		go s.sourceLoop(ctx)
	}
	srv := &http.Server{Addr: s.cfg.Listen, Handler: s.routes(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		s.stopStreams()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()
	if s.src != nil {
		s.log.Info("control plane listening", "addr", s.cfg.Listen, "projects", s.cfg.ProjectsDir,
			"projects_source", s.cfg.ProjectsSource.Type+" "+displayURL(s.cfg.ProjectsSource.URL))
	} else {
		s.log.Info("control plane listening", "addr", s.cfg.Listen, "projects", s.cfg.ProjectsDir)
	}
	err := srv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (s *Server) loop(ctx context.Context) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			s.stopPush()
			s.store.Close()
			return
		case <-t.C:
			s.reloadProjects()
			if n, err := s.store.RequeueExpired(); err != nil {
				s.log.Error("requeue", "err", err)
				s.report(errorReport{Kind: reportProcess, Op: "requeue", Message: err.Error()})
			} else if n > 0 {
				s.log.Warn("requeued runs with expired lease", "n", n)
			}
			s.advanceQueues()
			now := s.opts.now()
			s.markWorkersOffline(now)
			s.pruneChanges()
			s.gcPairings(now)
			s.gcSecretTransfers(now)
			s.gcLogins(now)
			s.sweepDevices(now)
			s.expireLiveActivities(now)
			if ps, err := s.store.ExpireCycles(); err != nil {
				s.log.Error("expire autopilot cycles", "err", err)
				s.report(errorReport{Kind: reportProcess, Op: "expire_cycles", Message: err.Error()})
			} else {
				for _, p := range ps {
					s.log.Warn("autopilot cycle failed: worker lease expired", "project", p)
					s.maybeAutoPause(p, "worker lease expired")
				}
			}
		}
	}
}
