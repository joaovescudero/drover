package server

// External source of project configs (server.yaml `projects_source`): a git
// repository or a .tar.gz/.zip served over HTTPS, with one directory per
// project under `path`. The server syncs it every `interval` (and on
// POST /api/projects/refresh) into <data_dir>/projects-source/ and loads it
// next to projects_dir (the local copy wins on a repeated id). Workers never
// talk to the source: they get the bundles as before.
//
// The credential is a server credential (like admin_token): it is resolved
// from its ref on every sync and never written to a remote URL, the git
// config, argv, logs, errors or the API.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/secrets"
)

// ProjectsSourceConfig is server.yaml `projects_source`.
type ProjectsSourceConfig struct {
	Type     string              `yaml:"type"` // git | archive
	URL      string              `yaml:"url"`
	Ref      string              `yaml:"ref"`  // git only: branch or tag (default main)
	Path     string              `yaml:"path"` // subdirectory with one dir per project (default ".")
	Interval config.Duration     `yaml:"interval"`
	Timeout  config.Duration     `yaml:"timeout"`
	Auth     *ProjectsSourceAuth `yaml:"auth"`
}

// ProjectsSourceAuth is the credential of the source.
type ProjectsSourceAuth struct {
	Token      string  `yaml:"token"`       // ref: osenv:X | file:/path
	Username   string  `yaml:"username"`    // git https (default x-access-token); archive: Basic auth
	SSHKey     string  `yaml:"ssh_key"`     // git ssh: private key file (0600)
	KnownHosts string  `yaml:"known_hosts"` // git ssh: known_hosts file
	Header     string  `yaml:"header"`      // archive: header name (default Authorization)
	Scheme     *string `yaml:"scheme"`      // archive: value prefix (default Bearer; "" = raw token)
}

const (
	defaultSourceInterval = time.Minute
	minSourceInterval     = 15 * time.Second
	defaultSourceTimeout  = 60 * time.Second
	defaultGitUser        = "x-access-token"
	sourceApplyTimeout    = 2 * time.Minute // local git reset/clean under reloadMu
)

// sourceBootTimeout caps the first sync inside New, which delays the HTTP
// listener (var so tests can lower it).
var sourceBootTimeout = 10 * time.Second

var scpLikeRe = regexp.MustCompile(`^[A-Za-z0-9._-]+@[A-Za-z0-9.-]+:[^/]`)

// urlKind classifies the source URL: https, http, ssh or file.
func (c *ProjectsSourceConfig) urlKind() (string, error) {
	if c.Type == protocol.ProjectSourceGit && !strings.Contains(c.URL, "://") && scpLikeRe.MatchString(c.URL) {
		return "ssh", nil
	}
	u, err := url.Parse(c.URL)
	if err != nil || u.Scheme == "" {
		return "", errors.New("projects_source.url is not a valid URL")
	}
	if u.User != nil {
		if _, hasPass := u.User.Password(); hasPass || u.Scheme != "ssh" {
			return "", errors.New("projects_source.url must not carry credentials (use projects_source.auth)")
		}
	}
	switch s := strings.ToLower(u.Scheme); {
	case s == "https", s == "http":
		if u.Host == "" {
			return "", errors.New("projects_source.url has no host")
		}
		return s, nil
	case c.Type == protocol.ProjectSourceGit && (s == "ssh" || s == "git+ssh"):
		return "ssh", nil
	case c.Type == protocol.ProjectSourceGit && s == "file":
		return "file", nil
	}
	if c.Type == protocol.ProjectSourceGit {
		return "", errors.New("projects_source.url must be https://, ssh:// or git@host:org/repo.git")
	}
	return "", errors.New("projects_source.url must be https://")
}

func isLoopbackHost(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	h := u.Hostname()
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// validate checks the block and fills its defaults (idempotent). Errors never
// include a credential (nor the URL, which might carry one by mistake).
func (c *ProjectsSourceConfig) validate() error {
	switch c.Type {
	case protocol.ProjectSourceGit, protocol.ProjectSourceArchive:
	case "":
		return errors.New("projects_source.type is required (git or archive)")
	default:
		return errors.New("projects_source.type must be git or archive")
	}
	if strings.TrimSpace(c.URL) == "" {
		return errors.New("projects_source.url is required")
	}
	kind, err := c.urlKind()
	if err != nil {
		return err
	}
	if c.Type == protocol.ProjectSourceGit {
		if c.Ref == "" {
			c.Ref = "main"
		}
		if strings.HasPrefix(c.Ref, "-") || strings.ContainsAny(c.Ref, " \t\n:~^?*[\\") || strings.Contains(c.Ref, "..") {
			return errors.New("projects_source.ref is not a valid branch or tag name")
		}
	} else if c.Ref != "" {
		return errors.New("projects_source.ref is only for type git (archive: put the version in the url)")
	}
	if c.Path == "" {
		c.Path = "."
	}
	c.Path = filepath.ToSlash(filepath.Clean(c.Path))
	if !filepath.IsLocal(c.Path) && c.Path != "." {
		return errors.New("projects_source.path must be a relative path inside the source (no .. or leading /)")
	}
	if c.Interval == 0 {
		c.Interval = config.Duration(defaultSourceInterval)
	}
	if c.Interval.D() < minSourceInterval {
		return fmt.Errorf("projects_source.interval must be >= %s", minSourceInterval)
	}
	if c.Timeout == 0 {
		c.Timeout = config.Duration(defaultSourceTimeout)
	}
	if c.Timeout.D() <= 0 {
		return errors.New("projects_source.timeout must be > 0")
	}
	a := c.Auth
	if kind == "http" {
		if a != nil {
			return errors.New("projects_source: credentials are only sent over https:// (url is http://)")
		}
		if !isLoopbackHost(c.URL) {
			return errors.New("projects_source.url: http:// is only accepted for a loopback host; use https://")
		}
	}
	if kind == "file" && a != nil {
		return errors.New("projects_source.auth is not used with a file:// url")
	}
	if a == nil {
		if kind == "ssh" {
			return errors.New("projects_source.auth: an ssh url needs both ssh_key and known_hosts")
		}
		return nil
	}
	if kind == "ssh" {
		if a.Token != "" || a.Username != "" {
			return errors.New("projects_source.auth: token/username are not used with an ssh url (use ssh_key and known_hosts)")
		}
		if a.Header != "" || a.Scheme != nil {
			return errors.New("projects_source.auth: header/scheme are only for type archive")
		}
		if a.SSHKey == "" || a.KnownHosts == "" {
			return errors.New("projects_source.auth: an ssh url needs both ssh_key and known_hosts")
		}
		if strings.ContainsAny(a.SSHKey+a.KnownHosts, "'\n") {
			return errors.New("projects_source.auth: ssh_key/known_hosts paths must not contain quotes or newlines")
		}
		return nil
	}
	if a.SSHKey != "" || a.KnownHosts != "" {
		return errors.New("projects_source.auth: ssh_key/known_hosts are only for a git ssh url")
	}
	if a.Token == "" {
		return errors.New("projects_source.auth.token is required (osenv:NAME or file:/path)")
	}
	if c.Type == protocol.ProjectSourceGit {
		if a.Header != "" || a.Scheme != nil {
			return errors.New("projects_source.auth: header/scheme are only for type archive")
		}
		if a.Username == "" {
			a.Username = defaultGitUser
		}
		return nil
	}
	if a.Username != "" && (a.Header != "" || a.Scheme != nil) {
		return errors.New("projects_source.auth: username (Basic auth) cannot be combined with header/scheme")
	}
	if a.Header == "" {
		a.Header = "Authorization"
	}
	if strings.ContainsAny(a.Header, " :\r\n") {
		return errors.New("projects_source.auth.header is not a valid header name")
	}
	if a.Scheme == nil {
		b := "Bearer"
		a.Scheme = &b
	}
	return nil
}

// displayURL is the source URL without credentials, query or fragment.
func displayURL(raw string) string {
	if !strings.Contains(raw, "://") {
		return raw // scp-like git@host:org/repo.git
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "(invalid url)"
	}
	u.User, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", false, "", ""
	return u.String()
}

// ------------------------------------------------------------------ sources

// projSource is one kind of external source. fetch does the network part
// (outside reloadMu) and returns the step that swaps the files in place (run
// under reloadMu); nil when nothing changed. root and version describe the
// files in use and only change inside apply (or load, at startup).
type projSource interface {
	kind() string
	load() // reads the state left on disk by a previous run
	fetch(ctx context.Context, token string) (apply func(context.Context) (bool, error), err error)
	root() string    // directory with one dir per project ("" before the first good sync)
	version() string // short sha / ETag of the files in use
}

// errAuthRefused is returned on HTTP 401/403 (never with the token).
var errAuthRefused = errors.New("authentication refused by the source")

// sourceManager holds the source, its status and the sync coalescing.
type sourceManager struct {
	cfg *ProjectsSourceConfig
	src projSource

	flight sync.Mutex
	cur    *sourceCall // sync in progress (ticker and refresh join it)

	mu       sync.Mutex
	st       protocol.ProjectsSourceStatus
	tokens   []string        // every token value resolved so far (masked in messages)
	reported map[string]bool // error messages already reported (reset on success)
	booted   bool            // New synced successfully: sourceLoop waits for the ticker
}

type sourceCall struct {
	done chan struct{}
	err  error
}

// newSourceManager validates the config, resolves the credential once (so a
// bad ref fails the startup) and checks the ssh files.
func newSourceManager(cfg *Config) (*sourceManager, error) {
	c := cfg.ProjectsSource
	if c == nil {
		return nil, nil
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	m := &sourceManager{cfg: c, reported: map[string]bool{}}
	if _, err := m.token(); err != nil {
		return nil, err
	}
	if a := c.Auth; a != nil && a.SSHKey != "" {
		if err := checkKeyFile(a.SSHKey, "ssh_key", true); err != nil {
			return nil, err
		}
		if err := checkKeyFile(a.KnownHosts, "known_hosts", false); err != nil {
			return nil, err
		}
	}
	base := filepath.Join(cfg.DataDir, "projects-source")
	switch c.Type {
	case protocol.ProjectSourceGit:
		g, err := newGitSource(c, base)
		if err != nil {
			return nil, err
		}
		g.mask = m.mask
		m.src = g
	default:
		a := newArchiveSource(c, base)
		a.mask = m.mask
		m.src = a
	}
	m.st = protocol.ProjectsSourceStatus{Configured: true, Type: c.Type, URL: displayURL(c.URL), Ref: c.Ref, Path: c.Path,
		Interval: c.Interval.D().String()}
	return m, nil
}

func checkKeyFile(path, field string, private bool) error {
	st, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("projects_source.auth.%s: %v", field, errors.Unwrap(err))
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("projects_source.auth.%s: %s is not a regular file", field, path)
	}
	if private && st.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("projects_source.auth.%s: %s must not be readable by group/others (chmod 600; is %04o)", field, path, st.Mode().Perm())
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("projects_source.auth.%s: %s is not readable: %v", field, path, errors.Unwrap(err))
	}
	return f.Close()
}

// token resolves the credential ref again (a file: ref can change without a
// restart). Errors name the ref, never the value.
func (m *sourceManager) token() (string, error) {
	a := m.cfg.Auth
	if a == nil || a.Token == "" {
		return "", nil
	}
	v, err := secrets.NewStatic("server", nil).Resolve(a.Token)
	if err == nil && v == "" {
		err = errors.New("resolved to an empty value")
	}
	if err != nil {
		return "", fmt.Errorf("projects_source.auth.token: %v", err)
	}
	m.mu.Lock()
	if !slices.Contains(m.tokens, v) {
		m.tokens = append(m.tokens, v)
	}
	m.mu.Unlock()
	return v, nil
}

var urlUserinfoRe = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/@\s]+@`)

// mask removes every credential from a message: the token values seen so
// far, Authorization/Bearer values, URL userinfo and query strings of the
// source URL.
func (m *sourceManager) mask(s string) string {
	if s == "" {
		return s
	}
	m.mu.Lock()
	toks := slices.Clone(m.tokens)
	m.mu.Unlock()
	slices.SortFunc(toks, func(a, b string) int { return len(b) - len(a) })
	for _, t := range toks {
		if len(t) >= 4 {
			s = strings.ReplaceAll(s, t, "***")
		}
	}
	if m.cfg.URL != "" {
		if d := displayURL(m.cfg.URL); d != m.cfg.URL {
			s = strings.ReplaceAll(s, m.cfg.URL, d)
		}
	}
	s = urlUserinfoRe.ReplaceAllString(s, "${1}***@")
	return secrets.RedactAuthorization(s)
}

// status returns a copy of the current status.
func (m *sourceManager) status() protocol.ProjectsSourceStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.st
	st.Projects, st.Conflicts = slices.Clone(st.Projects), slices.Clone(st.Conflicts)
	return st
}

func (m *sourceManager) setLoaded(ids, conflicts []string) {
	m.mu.Lock()
	m.st.Projects, m.st.Conflicts = ids, conflicts
	m.mu.Unlock()
}

// record stores the result of a sync. It returns the report to send when an
// error persisted for grace (once per distinct message).
func (m *sourceManager) record(err error, changed bool, version string, grace time.Duration) *errorReport {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	m.st.LastSyncAt = now
	if version != "" {
		m.st.Version = version
	}
	if err == nil {
		m.st.LastOKAt, m.st.LastError, m.st.ErrorSince = now, "", time.Time{}
		if changed {
			m.st.LastChangeAt = now
		}
		clear(m.reported)
		return nil
	}
	msg := err.Error()
	if m.st.LastError == "" {
		m.st.ErrorSince = now
	}
	m.st.LastError = msg
	if now.Sub(m.st.ErrorSince) < grace || m.reported[msg] {
		return nil
	}
	m.reported[msg] = true
	return &errorReport{Kind: reportProcess, Op: "projects_source",
		Message: fmt.Sprintf("projects_source (%s %s) failing for %s; using the last good version: %s",
			m.st.Type, m.st.URL, now.Sub(m.st.ErrorSince).Round(time.Second), msg)}
}

// ------------------------------------------------------------------ server side

// syncSource fetches the source and applies a new version. Concurrent calls
// join the one in progress; with force (refresh button) a sync that was
// already running may predate the push, so one more runs after it, and the
// projects are reloaded even without a new version. Without a source it only
// reloads projects_dir.
func (s *Server) syncSource(ctx context.Context, force bool) error {
	m := s.src
	if m == nil {
		if force {
			for _, r := range s.reloadProjects() {
				s.report(r)
			}
		}
		return nil
	}
	m.flight.Lock()
	stale := m.cur // already running when this call arrived
	for m.cur != nil {
		c := m.cur
		m.flight.Unlock()
		select {
		case <-c.done:
		case <-ctx.Done():
			return ctx.Err()
		}
		if !force {
			return c.err
		}
		if c != stale { // started after this call: fresh enough
			for _, r := range s.reloadProjects() {
				s.report(r)
			}
			return c.err
		}
		m.flight.Lock()
	}
	c := &sourceCall{done: make(chan struct{})}
	m.cur = c
	m.flight.Unlock()
	defer func() {
		m.flight.Lock()
		m.cur = nil
		m.flight.Unlock()
		close(c.done)
	}()
	c.err = s.doSyncSource(ctx, force)
	return c.err
}

func (s *Server) doSyncSource(ctx context.Context, force bool) error {
	m := s.src
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, m.cfg.Timeout.D())
	defer cancel()
	prevErr := m.status().LastError
	changed := false
	tok, err := m.token()
	if err == nil {
		var apply func(context.Context) (bool, error)
		apply, err = m.src.fetch(ctx, tok)
		if err == nil && apply != nil {
			actx, acancel := context.WithTimeout(context.Background(), sourceApplyTimeout)
			s.reloadMu.Lock()
			changed, err = apply(actx)
			s.reloadMu.Unlock()
			acancel()
		}
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() != nil && parent.Err() == nil {
			err = fmt.Errorf("timeout after %s: %w", m.cfg.Timeout.D(), err)
		}
		err = errors.New(m.mask(err.Error()))
		s.log.Warn("projects source sync failed; keeping the last good version", "type", m.cfg.Type, "url", displayURL(m.cfg.URL), "err", err)
	} else if changed {
		s.log.Info("projects source updated", "type", m.cfg.Type, "url", displayURL(m.cfg.URL), "version", m.src.version())
	}
	if changed || force {
		for _, r := range s.reloadProjects() {
			s.report(r)
		}
	}
	if rep := m.record(err, changed, m.src.version(), s.configGrace()); rep != nil {
		s.report(*rep)
	}
	// Open dashboards reload the card only when it has something new to show.
	if changed || m.status().LastError != prevErr {
		s.notifyProjects()
	}
	return err
}

// sourceLoop syncs the source every interval until ctx is done.
func (s *Server) sourceLoop(ctx context.Context) {
	m := s.src
	if !m.booted {
		s.syncSource(ctx, false)
	}
	t := time.NewTicker(m.cfg.Interval.D())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.syncSource(ctx, false)
		}
	}
}

// bootSource loads the state left on disk and, when there is none (first
// start), runs the first sync now so the source's projects are there from the
// start. It waits at most sourceBootTimeout; on failure the server starts
// with the local projects and sourceLoop tries again right away.
func (s *Server) bootSource() {
	m := s.src
	if m == nil {
		return
	}
	removeSourceLeftovers(filepath.Join(s.cfg.DataDir, "projects-source"))
	m.src.load()
	if v := m.src.version(); v != "" {
		m.mu.Lock()
		m.st.Version = v
		m.mu.Unlock()
	}
	if m.src.root() != "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), sourceBootTimeout)
	defer cancel()
	if err := s.syncSource(ctx, false); err != nil {
		s.log.Error("first projects source sync failed; starting with the local projects only", "err", err)
		return
	}
	m.booted = true
}

// removeSourceLeftovers deletes the temp files of a sync cut by a crash/kill.
func removeSourceLeftovers(base string) {
	for _, pat := range []string{"git-tmp-*", "archive/extract-*", "archive/download-*"} {
		dir, name := filepath.Split(filepath.Join(base, filepath.FromSlash(pat)))
		ents, _ := os.ReadDir(dir) // no Glob: data_dir may hold pattern characters
		for _, e := range ents {
			if ok, _ := filepath.Match(name, e.Name()); ok {
				os.RemoveAll(filepath.Join(dir, e.Name()))
			}
		}
	}
}

func (s *Server) sourceStatus() protocol.ProjectsSourceStatus {
	if s.src == nil {
		return protocol.ProjectsSourceStatus{}
	}
	return s.src.status()
}

// notifyProjects tells the open dashboards to reload the projects.
func (s *Server) notifyProjects() {
	s.projGen.Add(1)
	s.hub.Notify()
}

// hProjectsSource is GET /api/projects/source.
func (s *Server) hProjectsSource(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.sourceStatus())
}

// hProjectsRefresh is POST /api/projects/refresh: sync the source and reload
// every project now. The answer is the source status (last_error says if the
// sync failed; the last good version stays in use).
func (s *Server) hProjectsRefresh(w http.ResponseWriter, r *http.Request) {
	if err := s.syncSource(r.Context(), true); err != nil {
		s.log.Info("projects refresh requested: sync failed", "err", err)
	} else {
		s.log.Info("projects refreshed")
	}
	s.notifyProjects()
	writeJSON(w, s.sourceStatus())
}
