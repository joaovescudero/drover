// Package server is the control plane: run state, scheduling, config
// distribution, the REST API and the web dashboard. It never holds project
// secrets; those stay on worker hosts.
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/joaovescudero/drover/internal/attachments"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/engine"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/store"

	"gopkg.in/yaml.v3"
)

const (
	leaseFor     = 2 * time.Minute  // run lease, renewed by heartbeats
	onlineWithin = 45 * time.Second // worker considered online
	stickyFor    = 15 * time.Minute // runs stay pinned to their worker this long after it goes offline
	// yieldGrace is how long a queued run is held for a less loaded worker
	// before any worker may lease it (see leaseYield).
	yieldGrace = 15 * time.Second
)

// Config is server.yaml.
type Config struct {
	Listen      string            `yaml:"listen"`
	DataDir     string            `yaml:"data_dir"`
	ProjectsDir string            `yaml:"projects_dir"`
	AdminToken  string            `yaml:"admin_token"` // ref: osenv:X | file:/path
	Workers     map[string]string `yaml:"workers"`     // worker id -> token ref
	// ErrorReports turns unexpected drover failures into issues of a
	// project (absent or disabled = off).
	ErrorReports *ErrorReportsConfig `yaml:"error_reports"`
	// WorkerBinariesDir holds drover-<os>-<arch> builds that workers
	// update themselves from (absent: DefaultWorkerBinariesDir; "" or a
	// missing dir: worker auto-update off).
	WorkerBinariesDir *string `yaml:"worker_binaries_dir"`
	// Push sends APNs alerts to the apps (absent or disabled = off).
	Push *PushConfig `yaml:"push"`
	// ProjectsSource is an external source of project configs (git or an
	// archive over HTTPS), loaded next to ProjectsDir (absent = off).
	ProjectsSource *ProjectsSourceConfig `yaml:"projects_source"`
	// WebDir is a directory of static files served at / (the web dashboard
	// from the drover-ui repo, its web/ folder). Absent or "": the server only
	// serves the API, and / answers with a short notice.
	WebDir string `yaml:"web_dir"`
	// Version is the server binary's version (set by main, shown to workers
	// and on the dashboard).
	Version string `yaml:"-"`
}

// LoadConfig reads server.yaml (paths relative to the file).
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
	base := filepath.Dir(path)
	abs := func(p, def string) string {
		if p == "" {
			p = def
		}
		if strings.HasPrefix(p, "~/") {
			home, _ := os.UserHomeDir()
			p = filepath.Join(home, p[2:])
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(base, p)
		}
		return p
	}
	c.DataDir = abs(c.DataDir, "data")
	c.ProjectsDir = abs(c.ProjectsDir, "projects")
	if c.WebDir != "" {
		c.WebDir = abs(c.WebDir, "")
	}
	if c.WorkerBinariesDir != nil && *c.WorkerBinariesDir != "" {
		d := abs(*c.WorkerBinariesDir, "")
		c.WorkerBinariesDir = &d
	}
	if c.Push != nil && c.Push.APNs != nil && c.Push.APNs.KeyFile != "" {
		c.Push.APNs.KeyFile = abs(c.Push.APNs.KeyFile, "")
	}
	if ps := c.ProjectsSource; ps != nil {
		if a := ps.Auth; a != nil {
			if a.SSHKey != "" {
				a.SSHKey = abs(a.SSHKey, "")
			}
			if a.KnownHosts != "" {
				a.KnownHosts = abs(a.KnownHosts, "")
			}
		}
		if err := ps.validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:7420"
	}
	return &c, nil
}

type projectEntry struct {
	origin   string         // protocol.ProjectSource*: local (projects_dir), git or archive
	root     string         // directory holding the project's dir
	conflict string         // the same id also exists in the other origin (local wins)
	bundle   *config.Bundle // in use: project.yaml + dashboard settings (last good one on error)
	base     *config.Bundle // project.yaml alone; nil while the files on disk are invalid
	err      error
	errSince time.Time // first reload that saw err
	reported bool      // err already returned for reporting
}

// configGrace is how long a project config error must persist to be reported.
func (s *Server) configGrace() time.Duration {
	if c := s.cfg.ErrorReports; c != nil && c.ConfigGrace > 0 {
		return c.ConfigGrace.D()
	}
	return defaultConfigGrace
}

// Server is the control plane.
type Server struct {
	cfg     *Config
	store   *store.Store
	log     *slog.Logger
	admin   string
	workers map[string]string // token -> worker id

	mu       sync.RWMutex
	projects map[string]projectEntry
	reloadMu sync.Mutex // serializes project reloads (disk + settings) and source swaps

	src         *sourceManager       // external projects source (nil = projects_dir only)
	projGen     atomic.Int64         // bumped when the projects change: streams send "projects"
	projSig     string               // ids/versions/errors of the last reload (reloadMu)
	conflictAt  map[string]time.Time // id -> first reload that saw the conflict (reloadMu)
	conflictRep map[string]bool      // conflicts already reported (reloadMu)

	hist workerHistory // recent CPU/RAM samples per worker (memory only)

	bins binaryIndex // worker binaries by os/arch (nil: auto-update off)

	reports     *ErrorReportsConfig // nil = error reports disabled
	syncReports bool                // tests: report inline instead of in a goroutine
	onReport    func(errorReport)   // tests: sees every report, even with reports disabled

	afterProjectsFor func()           // tests: runs after each projectsFor (nil in production)
	leaseWait        time.Duration    // tests: lease long-poll length (0 = 20s)
	clock            func() time.Time // tests: the quota gate's clock (nil = time.Now)
	qcMu             sync.Mutex       // guards qc
	qc               map[string]quotaCacheEntry

	hub      *hub          // wakes GET /api/stream after store changes
	stopping chan struct{} // closed on shutdown: ends the open streams
	stopOnce sync.Once

	offlineMu      sync.Mutex
	offlineChecked time.Time // last markWorkersOffline

	lastDeviceSweep time.Time // last sweepDevices run (loop goroutine only)
	lastLAExpire    time.Time // last expireLiveActivities run (loop goroutine only)

	push *pusher // nil = push disabled
}

func New(cfg *Config, log *slog.Logger) (*Server, error) {
	// Resolve and validate every token before touching the data dir so a bad
	// config never leaks a DB handle.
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
	st, err := store.Open(filepath.Join(cfg.DataDir, "drover.db"))
	if err != nil {
		return nil, err
	}
	s := &Server{cfg: cfg, store: st, log: log, admin: admin, workers: workers, projects: map[string]projectEntry{}, push: pusher,
		hub: newHub(), stopping: make(chan struct{}), offlineChecked: time.Now(), src: src,
		conflictAt: map[string]time.Time{}, conflictRep: map[string]bool{}}
	st.OnChange = s.hub.Notify
	st.WorkerOnline = onlineWithin
	binDir := DefaultWorkerBinariesDir
	if cfg.WorkerBinariesDir != nil {
		binDir = *cfg.WorkerBinariesDir
	}
	s.bins = loadBinaries(binDir, log)
	s.bootSource()
	pending := s.reloadProjects()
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

// resolveTokens resolves admin_token and every worker token. It rejects
// short tokens, two workers sharing a token (one would silently shadow the
// other) and a worker token equal to admin_token (privilege escalation).
// Workers are checked in sorted id order so errors are deterministic. Errors
// never include a resolved token value.
func resolveTokens(cfg *Config) (string, map[string]string, error) {
	res := secrets.NewStatic("server", nil)
	admin, err := res.Resolve(cfg.AdminToken)
	if err == nil && len(admin) < 16 {
		err = fmt.Errorf("%s resolved to %d chars", cfg.AdminToken, len(admin))
	}
	if err != nil {
		return "", nil, fmt.Errorf("admin_token must resolve to >=16 chars (use osenv:NAME or file:/path): %v", err)
	}
	workers := make(map[string]string, len(cfg.Workers))
	for _, id := range sortedKeys(cfg.Workers) {
		ref := cfg.Workers[id]
		tok, err := res.Resolve(ref)
		if err == nil && len(tok) < 16 {
			err = fmt.Errorf("%s resolved to %d chars", ref, len(tok))
		}
		if err != nil {
			return "", nil, fmt.Errorf("worker %s token must resolve to >=16 chars: %v", id, err)
		}
		if tok == admin {
			return "", nil, fmt.Errorf("worker %s token is the same as admin_token; each worker needs its own token", id)
		}
		if prev, ok := workers[tok]; ok {
			return "", nil, fmt.Errorf("workers %s and %s resolve to the same token; each worker needs its own token", prev, id)
		}
		workers[tok] = id
	}
	return admin, workers, nil
}

// Run serves HTTP and background loops until ctx is done.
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
			for _, r := range s.reloadProjects() {
				s.report(r)
			}
			if n, err := s.store.RequeueExpired(); err != nil {
				s.log.Error("requeue", "err", err)
				s.report(errorReport{Kind: reportProcess, Op: "requeue", Message: err.Error()})
			} else if n > 0 {
				s.log.Warn("requeued runs with expired lease", "n", n)
			}
			s.advanceQueues()
			s.markWorkersOffline(time.Now())
			s.pruneChanges()
			s.sweepDevices(time.Now())
			s.expireLiveActivities(time.Now())
			if ps, err := s.store.ExpireCycles(); err != nil {
				s.log.Error("expire autopilot cycles", "err", err)
			} else {
				for _, p := range ps {
					s.log.Warn("autopilot cycle failed: worker lease expired", "project", p)
					s.maybeAutoPause(p, "worker lease expired")
				}
			}
		}
	}
}

// projectRoot is one directory with one dir per project.
type projectRoot struct{ origin, dir string }

// projectRoots are projects_dir and, once synced, the external source (in
// this order: a local project wins over the source's one with the same id).
func (s *Server) projectRoots() []projectRoot {
	roots := []projectRoot{{protocol.ProjectSourceLocal, s.cfg.ProjectsDir}}
	if s.src != nil {
		if d := s.src.src.root(); d != "" {
			roots = append(roots, projectRoot{s.src.src.kind(), d})
		}
	}
	return roots
}

// reloadProjects re-reads every project config. It returns the failures to
// report (a project config that became invalid or changed its error).
func (s *Server) reloadProjects() []errorReport {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	settings, err := s.store.AllProjectSettings()
	if err != nil {
		s.log.Error("read project settings", "err", err)
		settings = nil
	}
	var failures []errorReport
	next := map[string]projectEntry{}
	var srcIDs, conflicts []string
	for _, root := range s.projectRoots() {
		entries, err := os.ReadDir(root.dir)
		if err != nil {
			if root.origin == protocol.ProjectSourceLocal {
				if s.src != nil && errors.Is(err, fs.ErrNotExist) {
					continue // only the external source is used
				}
				s.log.Error("read projects dir", "err", err)
				return []errorReport{{Kind: reportProcess, Op: "read_projects_dir", Message: err.Error()}}
			}
			// The source checkout went missing: keep what was loaded from it.
			s.log.Error("read projects source dir", "err", err)
			s.mu.RLock()
			for id, e := range s.projects {
				if _, taken := next[id]; !taken && e.origin == root.origin {
					next[id] = e
					srcIDs = append(srcIDs, id)
				}
			}
			s.mu.RUnlock()
			continue
		}
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			id := e.Name()
			if prev, taken := next[id]; taken {
				prev.conflict = fmt.Sprintf("id %s exists in the local projects_dir and in the external source; using the local one", id)
				next[id] = prev
				conflicts = append(conflicts, id)
				continue
			}
			ent, fail := s.loadProject(id, root, settings[id])
			if fail != nil {
				failures = append(failures, *fail)
			}
			next[id] = ent
			if root.origin != protocol.ProjectSourceLocal {
				srcIDs = append(srcIDs, id)
			}
		}
	}
	failures = append(failures, s.trackConflicts(next, conflicts)...)
	if s.src != nil {
		slices.Sort(srcIDs)
		s.src.setLoaded(srcIDs, conflicts)
	}
	s.mu.Lock()
	s.projects = next
	s.mu.Unlock()
	if sig := projectsSig(next); sig != s.projSig {
		s.projSig = sig
		s.notifyProjects()
	}
	return failures
}

// trackConflicts logs a new id conflict and reports it once it persisted for
// configGrace (once per id). Callers hold reloadMu.
func (s *Server) trackConflicts(next map[string]projectEntry, ids []string) []errorReport {
	var out []errorReport
	now := time.Now()
	seen := map[string]bool{}
	for _, id := range ids {
		seen[id] = true
		at, ok := s.conflictAt[id]
		if !ok {
			at = now
			s.conflictAt[id] = now
			s.log.Warn("project id in projects_dir and in projects_source; using the local one", "project", id)
		}
		if !s.conflictRep[id] && now.Sub(at) >= s.configGrace() {
			s.conflictRep[id] = true
			out = append(out, errorReport{Kind: reportProcess, Project: id, Op: "projects_source", Message: next[id].conflict})
		}
	}
	for id := range s.conflictAt {
		if !seen[id] {
			delete(s.conflictAt, id)
			delete(s.conflictRep, id)
		}
	}
	return out
}

// projectsSig summarizes what the dashboard shows of the loaded projects.
func projectsSig(ps map[string]projectEntry) string {
	var b strings.Builder
	for _, id := range sortedKeys(ps) {
		e := ps[id]
		v := ""
		if e.bundle != nil {
			v = e.bundle.Version
		}
		es := ""
		if e.err != nil {
			es = e.err.Error()
		}
		fmt.Fprintf(&b, "%s|%s|%s|%s|%s\n", id, e.origin, v, es, e.conflict)
	}
	return b.String()
}

// reloadProject re-reads one project (after its settings changed), so the
// server uses the new config right away.
func (s *Server) reloadProject(id string) {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	s.mu.RLock()
	cur, known := s.projects[id]
	s.mu.RUnlock()
	root := projectRoot{protocol.ProjectSourceLocal, s.cfg.ProjectsDir}
	if known && cur.root != "" {
		root = projectRoot{cur.origin, cur.root}
	}
	if st, err := os.Stat(filepath.Join(root.dir, id)); err != nil || !st.IsDir() {
		return
	}
	ps, err := s.store.ProjectSettings(id)
	if err != nil {
		s.log.Error("read project settings", "project", id, "err", err)
		return
	}
	ent, fail := s.loadProject(id, root, ps)
	ent.conflict = cur.conflict
	s.mu.Lock()
	s.projects[id] = ent
	s.mu.Unlock()
	if fail != nil {
		s.report(*fail)
	}
}

// loadProject loads project.yaml from disk (the base) and the effective
// bundle with the saved settings on top. Callers hold reloadMu.
func (s *Server) loadProject(id string, root projectRoot, ps protocol.ProjectSettings) (projectEntry, *errorReport) {
	base, err := config.LoadBundle(os.DirFS(filepath.Join(root.dir, id)))
	if err == nil {
		err = s.checkBundle(base, id)
	}
	var b *config.Bundle
	if err == nil {
		if b, err = s.effectiveBundle(base, id, ps); err != nil {
			err = fmt.Errorf("project settings (dashboard): %w", err)
		}
	} else {
		base = nil
	}
	s.mu.RLock()
	prev, had := s.projects[id]
	s.mu.RUnlock()
	if err != nil {
		ent := projectEntry{origin: root.origin, root: root.dir, err: err, errSince: time.Now(), base: base}
		if had && prev.err != nil && prev.err.Error() == err.Error() {
			ent.errSince, ent.reported = prev.errSince, prev.reported
		}
		var fail *errorReport
		// Transient errors (config pulled before the binary that understands
		// it was rebuilt) fix themselves on restart: report only persistent ones.
		if !ent.reported && time.Since(ent.errSince) >= s.configGrace() {
			msg := "project config invalid: " + err.Error()
			if strings.Contains(err.Error(), "not found in type") {
				msg += fmt.Sprintf(" (persisted for %s; unknown field: the running binary may be older than the config — rebuild/restart, e.g. scripts/local.sh down && scripts/local.sh up)", s.configGrace())
			}
			fail = &errorReport{Kind: reportProcess, Project: id, Op: "project_config", Message: msg}
			ent.reported = true
		}
		if had && prev.bundle != nil {
			s.log.Error("project config invalid; keeping last good version", "project", id, "err", err)
			ent.bundle = prev.bundle
		}
		return ent, fail
	}
	if !had || prev.bundle == nil || prev.bundle.Version != b.Version {
		s.log.Info("project loaded", "project", id, "version", b.Version)
	}
	return projectEntry{origin: root.origin, root: root.dir, bundle: b, base: base}, nil
}

// checkBundle runs the server-side checks every loaded bundle must pass.
func (s *Server) checkBundle(b *config.Bundle, id string) error {
	if problems := engine.Lint(b); len(problems) > 0 {
		return fmt.Errorf("template problems: %s", strings.Join(problems, "; "))
	}
	if b.Project.ID != id {
		return fmt.Errorf("project id %q must match directory name %q", b.Project.ID, id)
	}
	for _, h := range b.Project.Health {
		for _, w := range h.Hosts {
			if _, ok := s.cfg.Workers[w]; !ok && w != "*" {
				return fmt.Errorf("health %s: unknown host %q (server.yaml workers)", h.Name, w)
			}
		}
	}
	for _, h := range b.Project.HostSetup {
		for _, w := range h.Hosts {
			if _, ok := s.cfg.Workers[w]; !ok && w != "*" {
				return fmt.Errorf("host_setup %s: unknown host %q (server.yaml workers)", h.Name, w)
			}
		}
	}
	return nil
}

// effectiveBundle builds the bundle workers get: the disk files plus the
// settings as SettingsFile (so they change Version). Empty settings return
// base itself.
func (s *Server) effectiveBundle(base *config.Bundle, id string, ps protocol.ProjectSettings) (*config.Bundle, error) {
	raw := ps.Canonical()
	if raw == "" {
		return base, nil
	}
	files := maps.Clone(base.Files)
	files[config.SettingsFile] = raw
	b, err := config.BundleFromFiles(files)
	if err != nil {
		return nil, err
	}
	return b, s.checkBundle(b, id)
}

func (s *Server) bundle(id string) (*config.Bundle, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.projects[id]
	return e.bundle, ok && e.bundle != nil
}

func (s *Server) projectIDs() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ids := make([]string, 0, len(s.projects))
	for id := range s.projects {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// ------------------------------------------------------------------ routes

type ctxKey int

const workerKey ctxKey = 1

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	if s.cfg.WebDir != "" {
		mux.Handle("GET /", http.FileServer(http.Dir(s.cfg.WebDir)))
	} else {
		mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			io.WriteString(w, "drover control plane: API only. Set web_dir in server.yaml to serve the web dashboard (github.com/joaovescudero/drover-ui).\n")
		})
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })

	// worker API
	mux.Handle("POST /api/worker/heartbeat", s.workerAuth(s.hHeartbeat))
	mux.Handle("GET /api/worker/bundle/{project}", s.workerAuth(s.hBundle))
	mux.Handle("POST /api/worker/intake", s.workerAuth(s.hIntake))
	mux.Handle("POST /api/worker/lease", s.workerAuth(s.hLease))
	mux.Handle("POST /api/worker/runs/{id}/update", s.workerAuth(s.hRunUpdate))
	mux.Handle("POST /api/worker/runs/{id}/events", s.workerAuth(s.hAddEvents))
	mux.Handle("POST /api/worker/runs/{id}/requeue-os", s.workerAuth(s.hRequeueOS))
	mux.Handle("GET /api/worker/runs/{id}/control", s.workerAuth(s.hControl))
	mux.Handle("GET /api/worker/ingest", s.workerAuth(s.hClaimIngest))
	mux.Handle("POST /api/worker/ingest/{id}/result", s.workerAuth(s.hIngestResult))
	mux.Handle("GET /api/worker/closes", s.workerAuth(s.hClaimCloses))
	mux.Handle("POST /api/worker/closes/{id}/result", s.workerAuth(s.hCloseResult))
	mux.Handle("GET /api/worker/attachments/{id}", s.workerAuth(s.hWorkerAttachment))
	mux.Handle("POST /api/worker/errors", s.workerAuth(s.hWorkerErrors))
	mux.Handle("POST /api/worker/autopilot/{project}/claim", s.workerAuth(s.hAutopilotClaim))
	mux.Handle("POST /api/worker/autopilot/{id}/result", s.workerAuth(s.hAutopilotResult))
	mux.Handle("POST /api/worker/queues/{id}/snapshot", s.workerAuth(s.hQueueSnapshot))
	mux.Handle("POST /api/worker/runs/{id}/queue", s.workerAuth(s.hQueuePropose))
	mux.Handle("GET /api/worker/binary/{os}/{arch}", s.workerAuth(s.hWorkerBinary))

	// admin API (dashboard + CLI)
	mux.Handle("GET /api/projects", s.adminAuth(s.hProjects))
	mux.Handle("GET /api/projects/source", s.adminAuth(s.hProjectsSource))
	mux.Handle("POST /api/projects/refresh", s.adminAuth(s.hProjectsRefresh))
	mux.Handle("PUT /api/projects/{id}/settings", s.adminAuth(s.hProjectSettings))
	mux.Handle("DELETE /api/projects/{id}/settings", s.adminAuth(s.hProjectSettings))
	mux.Handle("POST /api/projects/{id}/ping", s.adminAuth(s.hPing))
	mux.Handle("GET /api/workers", s.adminAuth(s.hWorkers))
	mux.Handle("PUT /api/workers/{id}/settings", s.adminAuth(s.hWorkerSettings))
	mux.Handle("DELETE /api/workers/{id}/settings", s.adminAuth(s.hWorkerSettings))
	mux.Handle("POST /api/workers/{id}/update", s.adminAuth(s.hForceUpdate))
	mux.Handle("GET /api/usage", s.adminAuth(s.hUsage))
	mux.Handle("GET /api/stream", s.adminAuth(s.hStream))
	mux.Handle("GET /api/runs", s.adminAuth(s.hListRuns))
	mux.Handle("POST /api/runs", s.adminAuth(s.hCreateRun))
	mux.Handle("GET /api/runs/{id}", s.adminAuth(s.hGetRun))
	mux.Handle("GET /api/runs/{id}/events", s.adminAuth(s.hEvents))
	mux.Handle("POST /api/runs/{id}/start", s.adminAuth(s.hStart))
	mux.Handle("POST /api/runs/{id}/cancel", s.adminAuth(s.hCancel))
	mux.Handle("POST /api/runs/{id}/retry", s.adminAuth(s.hRetry))
	mux.Handle("POST /api/runs/retry-failed", s.adminAuth(s.hRetryFailed))
	mux.Handle("POST /api/runs/{id}/close", s.adminAuth(s.hClose))
	mux.Handle("POST /api/runs/{id}/decision", s.adminAuth(s.hDecision))
	mux.Handle("POST /api/runs/{id}/repo", s.adminAuth(s.hSetRepo))
	mux.Handle("GET /api/ingest", s.adminAuth(s.hListIngest))
	mux.Handle("POST /api/ingest", s.adminAuth(s.hCreateIngest))
	mux.Handle("POST /api/ingest/{id}/retry", s.adminAuth(s.hRetryIngest))
	mux.Handle("POST /api/attachments", s.adminAuth(s.hUploadAttachment))
	mux.Handle("GET /api/attachments/{id}", s.adminAuth(s.hGetAttachment))
	mux.Handle("GET /api/autopilot", s.adminAuth(s.hAutopilotList))
	mux.Handle("POST /api/autopilot/{project}/{action}", s.adminAuth(s.hAutopilotAction))
	mux.Handle("PUT /api/autopilot/{project}/limits", s.adminAuth(s.hAutopilotLimits))
	mux.Handle("DELETE /api/autopilot/{project}/limits", s.adminAuth(s.hAutopilotLimits))
	mux.Handle("GET /api/queues", s.adminAuth(s.hListQueues))
	mux.Handle("POST /api/queues", s.adminAuth(s.hCreateQueue))
	mux.Handle("GET /api/queues/{id}", s.adminAuth(s.hGetQueue))
	mux.Handle("POST /api/queues/{id}/items/{key}/skip", s.adminAuth(s.hQueueSkip))
	mux.Handle("POST /api/queues/{id}/{action}", s.adminAuth(s.hQueueAction))
	mux.Handle("POST /api/devices", s.adminAuth(s.hRegisterDevice))
	mux.Handle("DELETE /api/devices/{token}", s.adminAuth(s.hDeleteDevice))
	return securityHeaders(mux)
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		h.ServeHTTP(w, r)
	})
}

func bearer(r *http.Request) string {
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

func (s *Server) adminAuth(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(bearer(r)), []byte(s.admin)) != 1 {
			httpErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		h(w, r)
	})
}

func (s *Server) workerAuth(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := bearer(r)
		var id string
		for t, wid := range s.workers {
			if subtle.ConstantTimeCompare([]byte(tok), []byte(t)) == 1 {
				id = wid
			}
		}
		if id == "" {
			httpErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), workerKey, id)))
	})
}

func workerID(r *http.Request) string { return r.Context().Value(workerKey).(string) }

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func httpErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func decode(r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(nil, r.Body, 32<<20)).Decode(v)
}

// ------------------------------------------------------------------ worker handlers

// projectsFor returns projects a worker may serve given its request filter.
func (s *Server) projectsFor(worker string, wanted []string) []string {
	want := map[string]bool{}
	for _, p := range wanted {
		want[p] = true
	}
	var out []string
	for _, id := range s.projectIDs() {
		b, ok := s.bundle(id)
		if !ok || !b.Project.AllowsHost(worker) {
			continue
		}
		if len(wanted) > 0 && !want[id] {
			continue
		}
		out = append(out, id)
	}
	if s.afterProjectsFor != nil {
		s.afterProjectsFor()
	}
	return out
}

func (s *Server) hHeartbeat(w http.ResponseWriter, r *http.Request) {
	id := workerID(r)
	var hb protocol.HeartbeatRequest
	if err := decode(r, &hb); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	if err := s.store.Heartbeat(id, hb); err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	s.store.ReclaimActive(id, hb.ActiveRuns, leaseFor)
	s.store.RenewLeases(id, hb.ActiveRuns, leaseFor)
	s.store.RenewCycles(id, hb.AutopilotCycles, cycleLease)
	s.store.RenewIngests(id, hb.ActiveIngests)
	s.store.RenewCloses(id, hb.ActiveCloses)
	s.hist.add(id, hb.Stats)
	resp := protocol.HeartbeatResponse{Projects: map[string]string{}}
	ws, err := s.store.WorkerSettings(id)
	if err == nil && ws.Version != "" {
		resp.Settings = &ws
	}
	resp.Update = s.updateFor(id, hb, ws)
	mine := s.projectsFor(id, hb.Projects)
	for _, p := range mine {
		if u := hb.Usage[p]; u != nil {
			s.store.SetUsage(p, u)
		}
	}
	s.notePings(id, mine, hb.Pings)
	for _, p := range mine {
		// The entry may have lost its bundle since projectsFor (reload):
		// treat it as unassigned for this beat.
		b, ok := s.bundle(p)
		if !ok {
			continue
		}
		resp.Projects[p] = b.Version
	}
	// Tracker owner (intake polling + ingest): first online worker (by id) serving the project.
	owned := s.ownedProjects(id, mine)
	for _, p := range owned {
		b, ok := s.bundle(p)
		if !ok {
			continue
		}
		if b.Project.Intake.Enabled && b.Project.Tracker.Type != "none" {
			resp.Intake = append(resp.Intake, p)
			if ts, err := s.store.OpenQueueTargets(p); err == nil && len(ts) > 0 {
				if resp.Queues == nil {
					resp.Queues = map[string][]protocol.QueueTarget{}
				}
				resp.Queues[p] = ts
			}
		}
		if b.Project.UsesIngest() {
			resp.Ingest = true
		}
	}
	resp.Close, _ = s.store.HasPendingCloses(owned)
	s.heartbeatQuota(mine, s.now(), &resp)
	s.heartbeatAutopilot(owned, &resp)
	s.heartbeatPings(id, owned, &resp, time.Now())
	resp.Cancel, _ = s.store.CancelledActive(hb.ActiveRuns)
	if lost, err := s.store.LostActive(id, hb.ActiveRuns); err == nil {
		resp.Cancel = append(resp.Cancel, lost...)
	}
	writeJSON(w, resp)
}

// ownedProjects returns which of `mine` this worker owns the tracker for.
func (s *Server) ownedProjects(id string, mine []string) []string {
	workers, _ := s.store.Workers(onlineWithin)
	var out []string
	for _, p := range mine {
		for _, wk := range workers {
			if wk.Online && serves(s.projectsFor(wk.ID, wk.Projects), p) {
				if wk.ID == id {
					out = append(out, p)
				}
				break
			}
		}
	}
	return out
}

func serves(list []string, p string) bool {
	for _, x := range list {
		if x == p {
			return true
		}
	}
	return false
}

func (s *Server) hBundle(w http.ResponseWriter, r *http.Request) {
	p := r.PathValue("project")
	b, ok := s.bundle(p)
	if !ok || !serves(s.projectsFor(workerID(r), nil), p) {
		httpErr(w, 403, "project not assigned to this worker")
		return
	}
	writeJSON(w, map[string]any{"version": b.Version, "files": b.Files})
}

func (s *Server) hIntake(w http.ResponseWriter, r *http.Request) {
	var req protocol.IntakeRequest
	if err := decode(r, &req); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	b, ok := s.bundle(req.Project)
	if !ok || !serves(s.projectsFor(workerID(r), nil), req.Project) {
		httpErr(w, 403, "project not assigned to this worker")
		return
	}
	status := protocol.StatusPending
	if b.Project.Intake.AutoStart {
		status = protocol.StatusQueued
	}
	created := 0
	// Tasks of an open queue start when the queue frees them, not on intake.
	queued, err := s.store.QueuedTaskKeys(req.Project)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	for _, t := range req.Tasks {
		if queued[t.Key] {
			continue
		}
		tj, _ := json.Marshal(t)
		// Seen row and run are written together: a failed insert leaves the
		// task unseen so the next intake poll retries it.
		run, _, err := s.store.CreateRunIfUnseen(req.Project, t.Key, t.Title, t.URL, engine.RouteRepo(&b.Project, t), status, tj)
		if err != nil {
			httpErr(w, 500, err.Error())
			return
		}
		// run is nil when the task was already seen or an active run for it
		// exists: each task is picked up once; re-run manually from the dashboard
		if run != nil {
			created++
			s.store.AddEvents(run.ID, []protocol.Event{{Kind: "info", Message: "discovered by intake on " + workerID(r)}})
		}
	}
	writeJSON(w, map[string]int{"created": created})
}

func (s *Server) hLease(w http.ResponseWriter, r *http.Request) {
	id := workerID(r)
	var req protocol.LeaseRequest
	if err := decode(r, &req); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	allowed := map[string]bool{}
	for _, p := range s.projectsFor(id, nil) {
		allowed[p] = true
	}
	var projects []string
	limits := map[string]int{}
	for _, p := range req.Projects {
		// The entry may have lost its bundle since projectsFor (reload):
		// skip it for this request, like an unassigned project.
		b, ok := s.bundle(p)
		if !ok || !allowed[p] {
			continue
		}
		projects = append(projects, p)
		limits[p] = b.Project.Intake.MaxConcurrent
	}
	wait := 20 * time.Second
	if s.leaseWait > 0 {
		wait = s.leaseWait
	}
	deadline := time.Now().Add(wait)
	for {
		// Projects whose subscription reached an ai.quota cap stay out of the
		// lease: their runs keep their place (and stickiness) in the queue.
		open := projects
		if held := s.quotaStates(projects, s.now(), true, false); len(held) > 0 {
			open = nil
			for _, p := range projects {
				if st := held[p]; st == nil || !st.Blocked {
					open = append(open, p)
				}
			}
		}
		run, err := s.store.LeaseYielding(id, req.OS, open, leaseFor, stickyFor, limits, s.leaseYield(id))
		if err != nil {
			httpErr(w, 500, err.Error())
			return
		}
		if run != nil {
			task, _ := s.store.TaskJSON(run.ID)
			s.store.AddEvents(run.ID, []protocol.Event{{Kind: "info", Message: "leased by worker " + id}})
			writeJSON(w, protocol.LeaseResponse{Run: run, Task: task})
			return
		}
		if time.Now().After(deadline) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// leaseYield balances runs across workers: a lease is a race between the
// workers polling, so without it the one closest to the server takes every
// new run while the others sit idle. For each project, the caller steps aside
// when another online worker serving it has free capacity and fewer active
// runs, and that worker's OS can run the run (requires_os). Runs pinned to
// the caller are never yielded.
func (s *Server) leaseYield(caller string) store.Yield {
	y := store.Yield{Grace: yieldGrace}
	workers, err := s.store.Workers(onlineWithin)
	if err != nil {
		return y // no balancing beats no lease
	}
	mine := -1
	for _, wk := range workers {
		if wk.ID == caller {
			mine = len(wk.ActiveRuns)
			for _, id := range wk.ActiveRuns {
				if y.Executing == nil {
					y.Executing = map[string]bool{}
				}
				y.Executing[id] = true
			}
		}
	}
	for _, wk := range workers {
		if wk.ID == caller || !wk.Online {
			continue
		}
		serves := map[string]bool{}
		for _, p := range s.projectsFor(wk.ID, wk.Projects) {
			serves[p] = true
		}
		for _, p := range s.projectIDs() {
			if !serves[p] {
				if y.Unassigned == nil {
					y.Unassigned = map[string][]string{}
				}
				y.Unassigned[p] = append(y.Unassigned[p], wk.ID)
			}
		}
	}
	if mine < 0 {
		return y // no heartbeat yet: load unknown
	}
	for _, wk := range workers {
		if wk.ID == caller || !wk.Online || len(wk.ActiveRuns) >= wk.Capacity || len(wk.ActiveRuns) >= mine {
			continue
		}
		goos := strings.ToLower(wk.OS)
		for _, p := range s.projectsFor(wk.ID, wk.Projects) {
			if y.Projects == nil {
				y.Projects = map[string]map[string]bool{}
			}
			if y.Projects[p] == nil {
				y.Projects[p] = map[string]bool{}
			}
			y.Projects[p][goos] = true
		}
	}
	return y
}

func (s *Server) hRunUpdate(w http.ResponseWriter, r *http.Request) {
	var u protocol.RunUpdate
	if err := decode(r, &u); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	if !protocol.WorkerReportable(u.Status) {
		httpErr(w, 400, fmt.Sprintf("invalid status %q: worker may only report running or a terminal status", u.Status))
		return
	}
	id := r.PathValue("id")
	// The wait the run was in before this update: a repeated "still waiting"
	// update must not notify again.
	var prevKey string
	if s.push != nil && u.Status == protocol.StatusRunning && (u.WaitingFor == "approval" || u.WaitingFor == "input") {
		if prev, err := s.store.GetRun(id); err == nil {
			prevKey = approvalKey(prev)
		}
	}
	if err := s.store.UpdateRun(id, workerID(r), u); errors.Is(err, store.ErrNotFound) {
		httpErr(w, 409, err.Error())
		return
	} else if err != nil {
		// A store failure, not a lost lease: 500 so the worker retries.
		httpErr(w, 500, err.Error())
		return
	}
	w.WriteHeader(204)
	s.pushAfterUpdate(id, u, prevKey)
	if protocol.Terminal(u.Status) {
		s.store.ClearCancel(id)
		s.reportRunFailure(id, workerID(r), u)
		s.advanceRunQueues(id)
	}
}

func (s *Server) hAddEvents(w http.ResponseWriter, r *http.Request) {
	var evs []protocol.Event
	if err := decode(r, &evs); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	run, err := s.store.GetRun(r.PathValue("id"))
	// The run's worker, or the worker doing the tracker/PR part of its close.
	if err != nil || (run.WorkerID != workerID(r) && !s.store.ClosingBy(run.ID, workerID(r))) {
		httpErr(w, 403, "run not leased by this worker")
		return
	}
	if err := s.store.AddEvents(run.ID, evs); err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	w.WriteHeader(204)
}

// hControl returns the cancel flag and human decisions of a run. Only the
// worker holding the run (runs.worker_id) may read them; status is not
// checked because the owner keeps polling through transient states (e.g.
// queued after RequeueExpired, or around the final update).
func (s *Server) hControl(w http.ResponseWriter, r *http.Request) {
	run, err := s.store.GetRun(r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		httpErr(w, 404, "run not found")
		return
	}
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if run.WorkerID != workerID(r) {
		httpErr(w, 403, "run not leased by this worker")
		return
	}
	c, err := s.store.Control(run.ID)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	writeJSON(w, c)
}

// ------------------------------------------------------------------ admin handlers

func (s *Server) hProjects(w http.ResponseWriter, r *http.Request) {
	settings, err := s.store.AllProjectSettings()
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	pings := s.pingStatuses(time.Now())
	quotas := s.quotaStates(s.projectIDs(), s.now(), false, false)
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []protocol.ProjectInfo{}
	for _, id := range sortedKeys(s.projects) {
		e := s.projects[id]
		pi := protocol.ProjectInfo{ID: id, Source: e.origin, Conflict: e.conflict}
		if e.err != nil {
			pi.Error = e.err.Error()
		}
		if b := e.bundle; b != nil {
			p := b.Project
			pi.Name, pi.Version, pi.Tracker, pi.Hosts, pi.Provider = p.Name, b.Version, p.Tracker.Type, p.Hosts, p.AI.Provider
			pi.Ingest = p.Ingest.Enabled
			pi.Autopilot = p.Autopilot.Enabled
			pi.ExternalWrites = p.ExternalWrites.Summary()
			pi.CloseTransition = p.Tracker.Transitions["closed"]
			for _, rc := range p.Repos {
				pi.Repos = append(pi.Repos, rc.Name)
			}
			pi.MCPServers = sortedKeys(p.AI.MCPServers)
			if wf := b.Workflows[p.Workflow]; wf != nil {
				pi.Workflow = wf.Steps
			}
			pi.Effective = protocol.ProjectFields(&b.Project)
		}
		if e.base != nil {
			pi.Base = protocol.ProjectFields(&e.base.Project)
		}
		pi.Settings = settings[id]
		pi.Ping = pings[id]
		pi.Quota = quotas[id]
		pi.Counts, _ = s.store.StatusCounts(id)
		out = append(out, pi)
	}
	writeJSON(w, out)
}

func sortedKeys[V any](m map[string]V) []string {
	k := make([]string, 0, len(m))
	for x := range m {
		k = append(k, x)
	}
	sort.Strings(k)
	return k
}

func (s *Server) hWorkers(w http.ResponseWriter, r *http.Request) {
	ws, err := s.workerList()
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	writeJSON(w, ws)
}

// workerList is GET /api/workers: known workers with their history and
// update state, plus configured workers that never checked in.
func (s *Server) workerList() ([]protocol.Worker, error) {
	ws, err := s.store.Workers(onlineWithin)
	if err != nil {
		return nil, err
	}
	// Configured workers that never checked in still show up (to be set up).
	seen := map[string]bool{}
	for i := range ws {
		seen[ws[i].ID] = true
		ws[i].History = s.hist.get(ws[i].ID)
		s.decorateUpdate(&ws[i])
	}
	for _, id := range sortedKeys(s.cfg.Workers) {
		if !seen[id] {
			st, _ := s.store.WorkerSettings(id)
			nw := protocol.Worker{ID: id, Settings: st, Projects: []string{}, ActiveRuns: []string{}}
			s.decorateUpdate(&nw)
			ws = append(ws, nw)
		}
	}
	if ws == nil {
		ws = []protocol.Worker{}
	}
	return ws, nil
}

func (s *Server) hListRuns(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	q := r.URL.Query()
	runs, err := s.store.ListRunsBy(q.Get("project"), q.Get("status"), q.Get("source"), limit)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if runs == nil {
		runs = []*protocol.Run{}
	}
	s.withQueueRefs(runs...)
	s.withOSAvailability(runs...)
	writeJSON(w, runs)
}

// withOSAvailability sets Run.OSUnavailable on queued runs requiring an OS
// that no online worker serving their project has. Workers are read once
// per call, and only when some run needs them.
func (s *Server) withOSAvailability(runs ...*protocol.Run) {
	need := false
	for _, r := range runs {
		if r.Status == protocol.StatusQueued && r.RequiresOS != "" {
			need = true
			break
		}
	}
	if !need {
		return
	}
	ws, err := s.store.Workers(onlineWithin)
	if err != nil {
		return
	}
	// os -> project -> served by an online worker of that os
	avail := map[string]map[string]bool{}
	for _, wk := range ws {
		goos := strings.ToLower(wk.OS)
		if !wk.Online || goos == "" {
			continue
		}
		if avail[goos] == nil {
			avail[goos] = map[string]bool{}
		}
		for _, p := range s.projectsFor(wk.ID, wk.Projects) {
			avail[goos][p] = true
		}
	}
	for _, r := range runs {
		if r.Status == protocol.StatusQueued && r.RequiresOS != "" {
			r.OSUnavailable = !avail[r.RequiresOS][r.Project]
		}
	}
}

// hRequeueOS is called by the worker that leased a run when the refreshed
// task requires an OS (os: label) other than its own: the run goes back to
// the queue for a worker of that OS. With requeue=false it only records the
// requirement (same OS as the worker, which keeps running it).
func (s *Server) hRequeueOS(w http.ResponseWriter, r *http.Request) {
	var req protocol.RequeueOSRequest
	if err := decode(r, &req); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	if !model.ValidGOOS(req.RequiresOS) {
		httpErr(w, 400, fmt.Sprintf("invalid requires_os %q (darwin or linux)", req.RequiresOS))
		return
	}
	requeue := req.Requeue == nil || *req.Requeue
	err := s.store.RequeueForOS(r.PathValue("id"), workerID(r), req.RequiresOS, requeue)
	switch {
	case errors.Is(err, store.ErrNotFound):
		httpErr(w, 404, "run not found")
	case errors.Is(err, store.ErrNotLeased):
		httpErr(w, 409, "run is not running on this worker")
	case err != nil:
		httpErr(w, 500, err.Error())
	default:
		w.WriteHeader(204)
	}
}

func (s *Server) hCreateRun(w http.ResponseWriter, r *http.Request) {
	var req protocol.CreateRunRequest
	if err := decode(r, &req); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	b, ok := s.bundle(req.Project)
	if !ok || req.TaskKey == "" {
		httpErr(w, 400, "unknown project or empty task_key")
		return
	}
	if req.Repo != "" {
		if _, ok := b.Project.Repo(req.Repo); !ok {
			httpErr(w, 400, "unknown repo")
			return
		}
	}
	status := protocol.StatusPending
	if req.Start {
		status = protocol.StatusQueued
	}
	s.store.MarkSeen(req.Project, req.TaskKey)
	tj, _ := json.Marshal(map[string]string{"key": req.TaskKey})
	run, err := s.store.CreateRun(req.Project, req.TaskKey, "", "", req.Repo, status, tj)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if run == nil {
		httpErr(w, 409, "an active run for this task already exists")
		return
	}
	s.store.AddEvents(run.ID, []protocol.Event{{Kind: "info", Message: "created manually"}})
	writeJSON(w, run)
}

func (s *Server) hGetRun(w http.ResponseWriter, r *http.Request) {
	run, err := s.store.GetRun(r.PathValue("id"))
	if err != nil {
		httpErr(w, 404, err.Error())
		return
	}
	s.withQueueRefs(run)
	s.withOSAvailability(run)
	c, _ := s.store.Control(run.ID)
	resp := map[string]any{"run": run, "control": c}
	key := approvalKey(run)
	if d, ok := c.Decisions[key]; ok && key != "" {
		// Already decided; the worker just hasn't consumed it yet. Hide the
		// form so the dashboard doesn't ask again.
		key = ""
		resp["decision_pending"] = map[string]any{"key": d.Key, "approved": d.Approved, "changes": d.Changes, "at": d.At}
	}
	resp["approval_key"] = key
	writeJSON(w, resp)
}

// approvalKey derives the key of the approval the run is waiting on.
func approvalKey(run *protocol.Run) string {
	if run.WaitingFor != "approval" && run.WaitingFor != "input" {
		return ""
	}
	var st struct {
		Visits map[string]int `json:"visits"`
		Ask    *struct {
			Key string `json:"key"`
		} `json:"ask"`
	}
	json.Unmarshal(run.State, &st)
	if st.Ask != nil && st.Ask.Key != "" {
		return st.Ask.Key
	}
	return fmt.Sprintf("%s#%d", run.CurrentStep, st.Visits[run.CurrentStep])
}

// acceptsChanges reports whether the approval the run waits on takes "request
// changes" (built-in spec review, or an approval step with changes_to).
func acceptsChanges(run *protocol.Run) bool {
	if run.WaitingFor != "approval" {
		return false
	}
	var st struct {
		Review *struct {
			Changes bool `json:"changes"`
		} `json:"review"`
	}
	json.Unmarshal(run.State, &st)
	return st.Review != nil && st.Review.Changes
}

func (s *Server) hEvents(w http.ResponseWriter, r *http.Request) {
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	evs, err := s.store.Events(r.PathValue("id"), after, 2000)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if evs == nil {
		evs = []protocol.Event{}
	}
	writeJSON(w, evs)
}

func (s *Server) adminEvent(id, msg string) {
	s.store.AddEvents(id, []protocol.Event{{Kind: "info", Message: msg}})
}

// statusErr maps a store status-transition error to an HTTP response.
func statusErr(w http.ResponseWriter, err error, conflictMsg string) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		httpErr(w, 404, "run not found")
	case errors.Is(err, store.ErrConflict):
		httpErr(w, 409, conflictMsg)
	case strings.Contains(err.Error(), "UNIQUE"):
		httpErr(w, 409, err.Error()) // e.g. another active run for the same task
	default:
		httpErr(w, 500, err.Error())
	}
}

func (s *Server) hStart(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.store.SetStatus(id, []string{protocol.StatusPending}, protocol.StatusQueued, "", ""); err != nil {
		statusErr(w, err, "run is not pending")
		return
	}
	s.adminEvent(id, "started from dashboard")
	w.WriteHeader(204)
}

func (s *Server) hCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	idle := []string{protocol.StatusPending, protocol.StatusQueued}
	// Try the status transition first; if the run moved on meanwhile, look at
	// its new status. One extra attempt covers a running run requeued between
	// the two reads; anything still racing after that gets a 409.
	for attempt := 0; ; attempt++ {
		err := s.store.SetStatus(id, idle, protocol.StatusCancelled, "", "cancelled")
		if err == nil {
			break
		}
		if !errors.Is(err, store.ErrConflict) {
			statusErr(w, err, "")
			return
		}
		run, err := s.store.GetRun(id)
		if err != nil {
			statusErr(w, err, "")
			return
		}
		if run.Status == protocol.StatusRunning {
			// Never overwrite running: flag it so the worker aborts on heartbeat.
			if err := s.store.Cancel(id); err != nil {
				httpErr(w, 500, err.Error())
				return
			}
			break
		}
		if protocol.Terminal(run.Status) {
			httpErr(w, 409, "run already finished")
			return
		}
		if attempt > 0 {
			httpErr(w, 409, "run status changed; try again")
			return
		}
	}
	s.adminEvent(id, "cancel requested")
	w.WriteHeader(204)
}

func (s *Server) hRetry(w http.ResponseWriter, r *http.Request) {
	var req protocol.RetryRequest
	decode(r, &req)
	run, err := s.store.GetRun(r.PathValue("id"))
	if err != nil {
		statusErr(w, err, "")
		return
	}
	switch err := s.retryOne(run, req.FromStep, ""); {
	case errors.Is(err, errRunActive), errors.Is(err, errCloseInProgress):
		httpErr(w, 409, err.Error())
	case err != nil:
		statusErr(w, err, "run still active") // 404, 409 for another active run for the task, else 500
	default:
		w.WriteHeader(204)
	}
}

var (
	errRunActive       = errors.New("run still active")
	errCloseInProgress = errors.New("close in progress") // a worker is closing it right now
)

// retryOne requeues a finished run from fromStep ("" = the step it stopped
// at; "end" or none = the start). Errors: errRunActive, errCloseInProgress,
// store.ErrNotFound, or the store's error (e.g. another active run for the
// same task). note tags the "retry from" event (e.g. "bulk").
func (s *Server) retryOne(run *protocol.Run, fromStep, note string) error {
	if !protocol.Terminal(run.Status) {
		return errRunActive
	}
	from := fromStep
	if from == "" {
		from = run.CurrentStep
	}
	if from == "end" {
		from = ""
	}
	// Visits restart on retry, so stale decisions would match the new
	// attempt's keys; RetryRun drops them together with the requeue.
	cleared, err := s.store.RetryRun(run.ID, nonEmpty(from, "@start"))
	if errors.Is(err, store.ErrCloseInProgress) {
		return errCloseInProgress
	}
	if errors.Is(err, store.ErrConflict) {
		return errRunActive // it left its terminal status concurrently
	}
	if err != nil {
		return err
	}
	msg := "retry from " + nonEmpty(from, "start")
	if note != "" {
		msg += " (" + note + ")"
	}
	s.adminEvent(run.ID, msg)
	if cleared > 0 {
		s.adminEvent(run.ID, fmt.Sprintf("previous decisions cleared (%d)", cleared))
	}
	return nil
}

// hRetryFailed requeues open failed runs in bulk, each from the step it
// failed at. Every run is checked again here (a dashboard list may be stale)
// and retried in its own transaction: a run that cannot be retried is
// reported in skipped and does not stop the others.
func (s *Server) hRetryFailed(w http.ResponseWriter, r *http.Request) {
	var req protocol.RetryFailedRequest
	if err := decode(r, &req); err != nil && !errors.Is(err, io.EOF) {
		httpErr(w, 400, err.Error())
		return
	}
	if len(req.IDs) > protocol.MaxRetryFailedIDs {
		httpErr(w, 400, fmt.Sprintf("too many ids (max %d)", protocol.MaxRetryFailedIDs))
		return
	}
	resp := protocol.RetryFailedResponse{Retried: []string{}, Skipped: []protocol.RetrySkip{}}
	skip := func(id, reason string) {
		resp.Skipped = append(resp.Skipped, protocol.RetrySkip{ID: id, Reason: reason})
	}
	var runs []*protocol.Run
	if len(req.IDs) > 0 {
		seen := map[string]bool{}
		for _, id := range req.IDs {
			if seen[id] {
				continue
			}
			seen[id] = true
			run, err := s.store.GetRun(id)
			if err != nil {
				skip(id, "run not found")
				continue
			}
			runs = append(runs, run)
		}
	} else {
		var err error
		if runs, err = s.store.ListOpenFailedRuns(req.Project, req.Source); err != nil {
			httpErr(w, 500, err.Error())
			return
		}
	}
	for _, run := range runs {
		switch {
		case !protocol.Terminal(run.Status):
			skip(run.ID, errRunActive.Error())
			continue
		case run.Status != protocol.StatusFailed:
			skip(run.ID, "run not failed ("+run.Status+")")
			continue
		case run.ClosedAt != nil:
			skip(run.ID, "run closed")
			continue
		}
		switch err := s.retryOne(run, "", "bulk"); {
		case errors.Is(err, store.ErrNotFound):
			skip(run.ID, "run not found")
		case err != nil && strings.Contains(err.Error(), "UNIQUE"):
			skip(run.ID, "another run for the task is active")
		case err != nil:
			skip(run.ID, err.Error())
		default:
			resp.Retried = append(resp.Retried, run.ID)
		}
	}
	writeJSON(w, resp)
}

func nonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (s *Server) hDecision(w http.ResponseWriter, r *http.Request) {
	var d protocol.Decision
	if err := decode(r, &d); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	if d.Changes {
		// "Request changes": the feedback is what goes back to the refinement.
		d.Comment = strings.TrimSpace(d.Comment)
		if d.Comment == "" {
			httpErr(w, 400, "changes requires a comment with the feedback")
			return
		}
		d.Approved = false
	}
	run, err := s.store.GetRun(r.PathValue("id"))
	if err != nil {
		httpErr(w, 404, err.Error())
		return
	}
	// Only the key the run is waiting on right now may be decided, and only
	// once: a stale tab or a click racing a retry must not store a decision
	// for a key the worker would later meet again without asking.
	want := approvalKey(run)
	if want == "" || run.Status != protocol.StatusRunning {
		httpErr(w, 409, "run is not waiting for approval or answers")
		return
	}
	if d.Key != "" && d.Key != want {
		httpErr(w, 409, fmt.Sprintf("decision key %q is stale; run is waiting for %q", d.Key, want))
		return
	}
	if d.Changes && !acceptsChanges(run) {
		// The worker would treat it as a rejection and fail the run.
		httpErr(w, 409, "this gate does not accept change requests")
		return
	}
	d.Key, d.RunID = want, run.ID
	ok, err := s.store.Decide(d)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if !ok {
		httpErr(w, 409, fmt.Sprintf("a decision was already recorded for %q", want))
		return
	}
	verb := "approved"
	switch {
	case d.Changes:
		verb = "changes requested"
	case !d.Approved:
		verb = "rejected"
	}
	s.adminEvent(run.ID, fmt.Sprintf("%s %s: %s", d.Key, verb, d.Comment))
	w.WriteHeader(204)
}

func (s *Server) hSetRepo(w http.ResponseWriter, r *http.Request) {
	var req protocol.SetRepoRequest
	if err := decode(r, &req); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	run, err := s.store.GetRun(r.PathValue("id"))
	if err != nil {
		httpErr(w, 404, err.Error())
		return
	}
	b, ok := s.bundle(run.Project)
	if !ok {
		httpErr(w, 400, "project not loaded")
		return
	}
	if _, ok := b.Project.Repo(req.Repo); !ok {
		httpErr(w, 400, "unknown repo")
		return
	}
	if run.Status != protocol.StatusPending && run.Status != protocol.StatusQueued {
		httpErr(w, 409, "cannot change repo: run is "+run.Status+" (only pending/queued runs)")
		return
	}
	// the store re-checks the status in the update (a lease may win the race)
	switch err := s.store.SetRepo(run.ID, req.Repo); {
	case errors.Is(err, store.ErrNotFound):
		httpErr(w, 404, err.Error())
		return
	case errors.Is(err, store.ErrRepoLocked):
		httpErr(w, 409, "run status changed; cannot change repo")
		return
	case err != nil:
		httpErr(w, 500, err.Error())
		return
	}
	s.adminEvent(run.ID, "repo set to "+req.Repo)
	w.WriteHeader(204)
}

// ------------------------------------------------------------------ ingest

// ingestTitle derives a title from the first meaningful briefing line.
func ingestTitle(briefing string) string {
	for _, l := range strings.Split(briefing, "\n") {
		l = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(l), "#*-> "))
		if l == "" {
			continue
		}
		if r := []rune(l); len(r) > 90 {
			l = strings.TrimSpace(string(r[:90])) + "…"
		}
		return l
	}
	return "Untitled briefing"
}

func (s *Server) hCreateIngest(w http.ResponseWriter, r *http.Request) {
	var req protocol.CreateIngestRequest
	if err := decode(r, &req); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	b, ok := s.bundle(req.Project)
	if !ok || !b.Project.Ingest.Enabled {
		httpErr(w, 400, "unknown project or ingest not enabled for it")
		return
	}
	req.Briefing = strings.TrimSpace(req.Briefing)
	if req.Briefing == "" {
		httpErr(w, 400, "briefing is empty")
		return
	}
	// Without a typed title, the first line stands in until the worker
	// generates one (title_auto).
	title := strings.TrimSpace(req.Title)
	auto := title == ""
	if auto {
		title = ingestTitle(req.Briefing)
	}
	in, err := s.store.CreateInboxIngest(req.Project, title, req.Briefing, req.Labels, auto)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	writeJSON(w, in)
}

func (s *Server) hListIngest(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListIngests(r.URL.Query().Get("project"), 100)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if list == nil {
		list = []*protocol.Ingest{}
	}
	for _, in := range list {
		if in.Source != protocol.SourceErrorReport {
			continue
		}
		if rep, err := s.store.ErrorReportByIngest(in.ID); err == nil {
			in.ReportCount, in.ReportProjects = rep.Count, rep.Projects
		}
	}
	writeJSON(w, list)
}

// hRetryIngest retries a failed ingest (requeued for a worker: a new
// tracker task) or a run_failed one (the run is created from the stored task,
// with no worker or tracker call).
func (s *Server) hRetryIngest(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	in, err := s.store.GetIngest(id)
	if errors.Is(err, store.ErrNotFound) {
		httpErr(w, 404, "ingest not found")
		return
	}
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	switch in.Status {
	case "failed":
		// Conditional requeue: a concurrent retry (or a status change since
		// the read) leaves nothing to requeue, reported as 404/409.
		err := s.store.RetryIngest(id)
		switch {
		case err == nil:
			w.WriteHeader(204)
		case errors.Is(err, store.ErrNotFound):
			httpErr(w, 404, "ingest not found")
		case errors.Is(err, store.ErrNotRetryable):
			httpErr(w, 409, "ingest not retryable")
		default:
			httpErr(w, 500, err.Error())
		}
	case "run_failed":
		s.retryIngestRun(w, id)
	default:
		httpErr(w, 409, "ingest not retryable")
	}
}

// retryIngestRun creates the missing run of a run_failed ingest. On failure
// the ingest goes back to run_failed with the new error.
func (s *Server) retryIngestRun(w http.ResponseWriter, id string) {
	// Conditional claim: of two concurrent retries only one gets here.
	in, tj, err := s.store.BeginIngestRunRetry(id)
	if errors.Is(err, store.ErrNotRetryable) || errors.Is(err, store.ErrNotFound) {
		httpErr(w, 409, "ingest not retryable")
		return
	}
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	fail := func(code int, msg string) {
		if err := s.store.MarkIngestRunFailed(id, string(tj), msg); err != nil {
			s.log.Warn("ingest: mark run failed", "ingest", id, "err", err)
		}
		s.log.Warn("ingest: retry run failed", "ingest", id, "project", in.Project, "err", msg)
		httpErr(w, code, msg)
	}
	var t model.Task
	if len(tj) == 0 || json.Unmarshal(tj, &t) != nil || t.Key == "" {
		fail(409, "stored task missing or invalid")
		return
	}
	runID, err := s.startIngestRun(in, &t, true)
	switch {
	case errors.Is(err, errProjectNotLoaded):
		fail(409, err.Error())
	case err != nil:
		fail(502, err.Error())
	case runID == "":
		fail(409, "run not created: no active run for "+t.Key)
	default:
		w.WriteHeader(204)
	}
}

var errProjectNotLoaded = errors.New("project not loaded")

// startIngestRun creates and links the run of a finished ingest when one is
// required (ingest.start_run, internal task, error report, autopilot) or
// force (operator retry of a run_failed ingest). It returns an error only
// when a run was due and could not be created; an active run for the task
// (CreateRun nil/nil) is not an error. With force, that active run is linked
// to the ingest instead.
func (s *Server) startIngestRun(in *protocol.Ingest, t *model.Task, force bool) (string, error) {
	isReport := in.Source == protocol.SourceErrorReport
	autopilot := in.Source == protocol.SourceAutopilot
	runID := ""
	b, ok := s.bundle(in.Project)
	if !ok && force {
		return "", errProjectNotLoaded
	}
	// Internal tasks exist nowhere else and error reports must fix
	// drover on their own: always start their run. Autopilot tasks
	// too: the loop waits on them.
	if ok && (force || b.Project.Ingest.StartRun || t.Internal || isReport || autopilot) {
		status := protocol.StatusPending
		if b.Project.Intake.AutoStart || isReport {
			status = protocol.StatusQueued
		}
		s.store.MarkSeen(in.Project, t.Key)
		// Lets workflows gate Inbox runs (.Task.Origin); error reports and
		// autopilot tasks skip that gate.
		t.Origin = model.OriginIngest
		if isReport {
			t.Origin = model.OriginErrorReport
		} else if autopilot {
			t.Origin = model.OriginAutopilot
		}
		tj, _ := json.Marshal(t)
		repo := in.Repo
		if repo == "" {
			repo = engine.RouteRepo(&b.Project, *t)
		}
		run, err := s.store.CreateRun(in.Project, t.Key, t.Title, t.URL, repo, status, tj)
		if err != nil {
			return "", fmt.Errorf("create run failed: %w", err)
		}
		if run != nil {
			runID = run.ID
			if autopilot {
				s.store.SetRunSource(run.ID, "autopilot")
				s.adminEvent(run.ID, "🤖 created by autopilot (ingest "+in.ID+")")
			} else {
				s.adminEvent(run.ID, "created from ingest "+in.ID)
			}
		} else if force {
			if active, err := s.store.ActiveRunForTask(in.Project, t.Key); err == nil {
				runID = active.ID
				s.adminEvent(runID, "linked to ingest "+in.ID)
			}
		}
	}
	if autopilot {
		s.store.LinkFinding(in.ID, t.Key, runID)
	}
	if runID != "" {
		if err := s.store.SetIngestRun(in.ID, runID); err != nil {
			s.log.Warn("ingest: set run failed", "ingest", in.ID, "run", runID, "err", err)
		}
	}
	return runID, nil
}

func (s *Server) hClaimIngest(w http.ResponseWriter, r *http.Request) {
	id := workerID(r)
	var projects []string
	for _, p := range s.ownedProjects(id, s.projectsFor(id, nil)) {
		if b, ok := s.bundle(p); ok && b.Project.UsesIngest() {
			projects = append(projects, p)
		}
	}
	list, err := s.store.ClaimIngests(id, projects)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if list == nil {
		list = []*protocol.Ingest{}
	}
	writeJSON(w, list)
}

func (s *Server) hIngestResult(w http.ResponseWriter, r *http.Request) {
	var res protocol.IngestResult
	if err := decode(r, &res); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	in, err := s.store.GetIngest(r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		httpErr(w, 404, "ingest not found")
		return
	}
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	// Quick reject before any side effect: only the worker holding the
	// ingest, and still allowed to serve its project, may post a result.
	// Same message whatever the reason, so it does not leak the owner or
	// whether the project exists.
	wid := workerID(r)
	if in.WorkerID != wid || in.Status != "processing" || !slices.Contains(s.projectsFor(wid, nil), in.Project) {
		httpErr(w, 409, "ingest not claimed by this worker")
		return
	}
	if res.Error != "" || res.Task == nil {
		msg := nonEmpty(res.Error, "worker returned no task")
		if err := s.store.FinishIngest(in.ID, wid, "", "", "", msg); errors.Is(err, store.ErrNotFound) {
			httpErr(w, 409, err.Error())
			return
		} else if err != nil {
			httpErr(w, 500, err.Error())
			return
		}
		s.addIngestCalls(in, wid, res.Calls)
		// A report that fails to become a task is not reported again (anti-loop).
		if in.Source != protocol.SourceErrorReport {
			s.report(errorReport{Kind: reportIngest, Project: in.Project, IngestID: in.ID, Worker: wid, Op: "ingest", Message: msg})
		}
		w.WriteHeader(204)
		return
	}
	t := res.Task
	// Commit the finish first: FinishIngest is a conditional single-row
	// update (worker_id + status='processing'), so of two racing or stale
	// results only one gets here; the other gets 409 with no side effect.
	// A store failure gets 500 (nothing committed): the worker retries with
	// the same task instead of giving up and having the ingest redone.
	// A title the worker generated replaces the first-line fallback.
	title := ""
	if in.TitleAuto && strings.TrimSpace(t.Title) != "" && t.Title != in.Title {
		title = t.Title
	}
	if err := s.store.FinishIngestTitled(in.ID, wid, t.Key, t.URL, title); errors.Is(err, store.ErrNotFound) {
		httpErr(w, 409, "ingest not claimed by this worker")
		return
	} else if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if title != "" {
		in.Title = title
	}
	s.addIngestCalls(in, wid, res.Calls)
	isReport := in.Source == protocol.SourceErrorReport
	if isReport {
		s.store.SetErrorReportTask(in.ID, t.Key, t.URL)
	}
	if _, err := s.startIngestRun(in, t, false); err != nil {
		// The tracker task exists but no run will execute it: make it visible
		// (run_failed) and retryable from the stored task. Still 204: the
		// worker did its job and a 5xx would make it create a second task.
		s.log.Warn("ingest: create run failed", "ingest", in.ID, "project", in.Project, "task", t.Key, "err", err)
		tj, _ := json.Marshal(t)
		if err := s.store.MarkIngestRunFailed(in.ID, string(tj), err.Error()); err != nil {
			s.log.Warn("ingest: mark run failed", "ingest", in.ID, "err", err)
		}
		// A report whose run fails is not reported again (anti-loop).
		if !isReport {
			s.report(errorReport{Kind: reportIngest, Project: in.Project, IngestID: in.ID, Worker: wid, Op: "create_run", Message: err.Error()})
		}
	}
	w.WriteHeader(204)
}

// addIngestCalls stores the agent calls a worker made for an ingest (its
// title) in the usage ledger. Resent records are ignored by id.
func (s *Server) addIngestCalls(in *protocol.Ingest, wid string, calls []protocol.UsageRecord) {
	if err := s.store.AddIngestCalls(in.Project, wid, calls); err != nil {
		s.log.Warn("ingest: store usage", "ingest", in.ID, "err", err)
	}
}

// ------------------------------------------------------------------ attachments

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// attachmentName keeps a safe base name with an extension matching mime.
func attachmentName(name, mime string) string {
	name = filepath.Base(strings.TrimSpace(name))
	name = strings.Trim(unsafeName.ReplaceAllString(name, "-"), "-.")
	if r := []rune(name); len(r) > 80 {
		name = string(r[:80])
	}
	ext := attachments.Ext(mime)
	if name == "" {
		return "image." + ext
	}
	if e := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), ".")); e != ext && !(ext == "jpg" && e == "jpeg") {
		name += "." + ext
	}
	return name
}

// hUploadAttachment stores a pasted image: raw body, type detected from the bytes.
func (s *Server) hUploadAttachment(w http.ResponseWriter, r *http.Request) {
	project := r.URL.Query().Get("project")
	if _, ok := s.bundle(project); !ok {
		httpErr(w, 400, "unknown project")
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, attachments.MaxSize))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			httpErr(w, http.StatusRequestEntityTooLarge, "image larger than 10 MB")
			return
		}
		httpErr(w, 400, err.Error())
		return
	}
	mime := http.DetectContentType(data)
	if _, ok := attachments.Allowed[mime]; !ok || len(data) == 0 {
		httpErr(w, http.StatusUnsupportedMediaType, "unsupported type ("+mime+"); use png, jpeg, gif or webp")
		return
	}
	a, err := s.store.CreateAttachment(project, attachmentName(r.URL.Query().Get("name"), mime), mime, data)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	a.Ref = attachments.Ref(a.Name, a.ID)
	writeJSON(w, a)
}

func (s *Server) serveAttachment(w http.ResponseWriter, a *protocol.Attachment, data []byte) {
	h := w.Header()
	h.Set("Content-Type", a.Mime)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", a.Name))
	h.Set("Content-Security-Policy", "default-src 'none'")
	h.Set("Cache-Control", "private, max-age=86400")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.Write(data)
}

func (s *Server) hGetAttachment(w http.ResponseWriter, r *http.Request) {
	a, data, err := s.store.GetAttachment(r.PathValue("id"))
	if err != nil {
		httpErr(w, 404, "attachment not found")
		return
	}
	s.serveAttachment(w, a, data)
}

// hWorkerAttachment serves only attachments of projects this worker serves.
func (s *Server) hWorkerAttachment(w http.ResponseWriter, r *http.Request) {
	a, data, err := s.store.GetAttachment(r.PathValue("id"))
	if err != nil || !serves(s.projectsFor(workerID(r), nil), a.Project) {
		httpErr(w, 404, "attachment not found")
		return
	}
	s.serveAttachment(w, a, data)
}
