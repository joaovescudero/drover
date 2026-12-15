package server

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
)

// ------------------------------------------------------------------ helpers

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func projYAMLFor(id string) string { return strings.Replace(projYAML, "id: alpha", "id: "+id, 1) }

const wfYAML = "steps:\n  - {id: gate, type: approval}\n"

// srcEnv is a server with a projects_source.
type srcEnv struct {
	s     *Server
	root  string
	logs  *syncBuf
	ts    *httptest.Server
	admin *client.Client
	toks  map[string]string
}

func newSrcEnv(t *testing.T, src *ProjectsSourceConfig, local map[string]string) (*srcEnv, error) {
	t.Helper()
	root := t.TempDir()
	for path, content := range local {
		writeFile(t, filepath.Join(root, "projects", path), content)
	}
	os.MkdirAll(filepath.Join(root, "projects"), 0o700)
	toks := map[string]string{"T_SA": strings.Repeat("a", 20), "T_SW1": strings.Repeat("b", 20)}
	for k, v := range toks {
		t.Setenv(k, v)
	}
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_SA", Workers: map[string]string{"w1": "osenv:T_SW1"}, ProjectsSource: src}
	logs := &syncBuf{}
	s, err := New(cfg, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		return nil, err
	}
	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)
	return &srcEnv{s: s, root: root, logs: logs, ts: ts, admin: client.New(ts.URL, toks["T_SA"]), toks: toks}, nil
}

func (e *srcEnv) info(t *testing.T) map[string]protocol.ProjectInfo {
	t.Helper()
	var ps []protocol.ProjectInfo
	if _, err := e.admin.Do(t.Context(), "GET", "/api/projects", nil, &ps); err != nil {
		t.Fatal(err)
	}
	out := map[string]protocol.ProjectInfo{}
	for _, p := range ps {
		out[p.ID] = p
	}
	return out
}

// gitRepo is a bare repo plus a work tree that pushes to it.
type gitRepo struct {
	t          *testing.T
	bare, work string
	env        []string
}

func newGitRepo(t *testing.T) *gitRepo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	d := t.TempDir()
	r := &gitRepo{t: t, bare: filepath.Join(d, "configs.git"), work: filepath.Join(d, "work"),
		env: []string{"PATH=" + os.Getenv("PATH"), "HOME=" + d, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t"}}
	r.git(d, "init", "--quiet", "--bare", "-b", "main", r.bare)
	r.git(d, "init", "--quiet", "-b", "main", r.work)
	r.git(r.work, "remote", "add", "origin", r.bare)
	return r
}

func (r *gitRepo) url() string { return "file://" + filepath.ToSlash(r.bare) }

func (r *gitRepo) git(dir string, args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = dir, r.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit writes files (path -> content; "" deletes) and pushes to main.
func (r *gitRepo) commit(files map[string]string) {
	r.t.Helper()
	for p, c := range files {
		full := filepath.Join(r.work, p)
		if c == "" {
			os.RemoveAll(full)
			continue
		}
		writeFile(r.t, full, c)
	}
	r.git(r.work, "add", "-A")
	r.git(r.work, "commit", "--quiet", "--allow-empty", "-m", "c")
	r.git(r.work, "push", "--quiet", "origin", "main")
}

func gitCfg(url string) *ProjectsSourceConfig {
	return &ProjectsSourceConfig{Type: "git", URL: url, Path: "projects", Interval: config.Duration(time.Minute)}
}

// ------------------------------------------------------------------ config

func TestProjectsSourceLoadConfig(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	os.WriteFile(key, []byte("k"), 0o600)
	base := "listen: 127.0.0.1:0\nadmin_token: osenv:X\nprojects_source:\n"
	cases := []struct{ yaml, want string }{
		{"  url: https://h/r.git\n", "type is required"},
		{"  type: svn\n  url: https://h/r\n", "must be git or archive"},
		{"  type: git\n", "url is required"},
		{"  type: git\n  url: https://h/r.git\n  interval: 5s\n", "interval must be >= 15s"},
		{"  type: git\n  url: git@github.com:o/r.git\n  auth: {ssh_key: key}\n", "needs both ssh_key and known_hosts"},
		{"  type: git\n  url: git@github.com:o/r.git\n  auth: {known_hosts: kh}\n", "needs both ssh_key and known_hosts"},
		{"  type: git\n  url: ssh://git@github.com/o/r.git\n", "needs both ssh_key and known_hosts"},
		{"  type: git\n  url: ssh://git@github.com/o/r.git\n  auth: {token: osenv:T, ssh_key: key, known_hosts: kh}\n", "token/username are not used"},
		{"  type: archive\n  url: https://h/a.tgz\n  ref: main\n", "ref is only for type git"},
		{"  type: archive\n  url: http://example.com/a.tgz\n  auth: {token: osenv:T}\n", "only sent over https"},
		{"  type: archive\n  url: http://example.com/a.tgz\n", "only accepted for a loopback host"},
		{"  type: git\n  url: https://user:SECRETPASS@h/r.git\n", "must not carry credentials"},
		{"  type: git\n  url: https://h/r.git\n  path: ../x\n", "relative path"},
		{"  type: archive\n  url: ftp://h/a.tgz\n", "must be https://"},
		{"  type: archive\n  url: https://h/a.tgz\n  auth: {token: osenv:T, username: u, header: X-T}\n", "cannot be combined"},
	}
	for _, c := range cases {
		p := filepath.Join(dir, "server.yaml")
		os.WriteFile(p, []byte(base+c.yaml), 0o600)
		_, err := LoadConfig(p)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: err = %v, want %q", c.yaml, err, c.want)
		}
		if err != nil && strings.Contains(err.Error(), "SECRETPASS") {
			t.Errorf("error leaks the password: %v", err)
		}
	}
	// defaults + paths relative to the file
	p := filepath.Join(dir, "server.yaml")
	os.WriteFile(p, []byte(base+"  type: git\n  url: git@github.com:o/r.git\n  auth: {ssh_key: key, known_hosts: kh}\n"), 0o600)
	c, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	ps := c.ProjectsSource
	if ps.Ref != "main" || ps.Path != "." || ps.Interval.D() != time.Minute || ps.Timeout.D() != 60*time.Second ||
		ps.Auth.SSHKey != key || ps.Auth.KnownHosts != filepath.Join(dir, "kh") {
		t.Fatalf("defaults: %+v %+v", ps, ps.Auth)
	}
	os.WriteFile(p, []byte(base+"  type: archive\n  url: https://h/a.tgz\n  auth: {token: osenv:T}\n"), 0o600)
	if c, err = LoadConfig(p); err != nil || c.ProjectsSource.Auth.Header != "Authorization" || *c.ProjectsSource.Auth.Scheme != "Bearer" {
		t.Fatalf("archive defaults: %v %+v", err, c.ProjectsSource.Auth)
	}
	os.WriteFile(p, []byte(base+"  type: archive\n  url: https://h/a.tgz\n  auth: {token: osenv:T, header: PRIVATE-TOKEN, scheme: \"\"}\n"), 0o600)
	if c, err = LoadConfig(p); err != nil || *c.ProjectsSource.Auth.Scheme != "" {
		t.Fatalf("raw scheme: %v", err)
	}
}

// TestProjectsSourceStartupErrors: a ref that does not resolve and an ssh key
// open to others fail New with a message that carries no value.
func TestProjectsSourceStartupErrors(t *testing.T) {
	_, err := newSrcEnv(t, &ProjectsSourceConfig{Type: "archive", URL: "https://example.invalid/a.tgz",
		Auth: &ProjectsSourceAuth{Token: "osenv:NOPE_NOT_SET_TOKEN"}}, nil)
	if err == nil || !strings.Contains(err.Error(), "projects_source.auth.token") || !strings.Contains(err.Error(), "NOPE_NOT_SET_TOKEN") {
		t.Fatalf("unresolved ref: %v", err)
	}
	dir := t.TempDir()
	key, kh := filepath.Join(dir, "key"), filepath.Join(dir, "kh")
	os.WriteFile(key, []byte("PRIVATE-KEY-BYTES"), 0o644)
	os.WriteFile(kh, []byte("h ssh-ed25519 AAAA"), 0o644)
	_, err = newSrcEnv(t, &ProjectsSourceConfig{Type: "git", URL: "git@github.com:o/r.git",
		Auth: &ProjectsSourceAuth{SSHKey: key, KnownHosts: kh}}, nil)
	if err == nil || !strings.Contains(err.Error(), "chmod 600") || strings.Contains(err.Error(), "PRIVATE-KEY-BYTES") {
		t.Fatalf("open key: %v", err)
	}
	_, err = newSrcEnv(t, &ProjectsSourceConfig{Type: "git", URL: "git@github.com:o/r.git",
		Auth: &ProjectsSourceAuth{SSHKey: key + "-missing", KnownHosts: kh}}, nil)
	if err == nil || !strings.Contains(err.Error(), "ssh_key") {
		t.Fatalf("missing key: %v", err)
	}
	_, err = newSrcEnv(t, &ProjectsSourceConfig{Type: "archive", URL: "http://example.com/a.tgz", Auth: &ProjectsSourceAuth{Token: "x"}}, nil)
	if err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("http with auth: %v", err)
	}
}

// ------------------------------------------------------------------ git

func TestProjectsSourceGit(t *testing.T) {
	r := newGitRepo(t)
	r.commit(map[string]string{
		"projects/beta/project.yaml":   projYAMLFor("beta"),
		"projects/beta/workflow.yaml":  wfYAML,
		"projects/gama/project.yaml":   projYAMLFor("gama"),
		"projects/gama/workflow.yaml":  wfYAML,
		"projects/alpha/project.yaml":  projYAMLFor("alpha"),
		"projects/alpha/workflow.yaml": wfYAML,
		"README.md":                    "configs",
	})
	e, err := newSrcEnv(t, gitCfg(r.url()), map[string]string{
		"alpha/project.yaml":  projYAMLFor("alpha") + "\n# local\n",
		"alpha/workflow.yaml": wfYAML,
	})
	if err != nil {
		t.Fatal(err)
	}
	ps := e.info(t)
	if ps["beta"].Source != "git" || ps["gama"].Source != "git" || ps["beta"].Version == "" {
		t.Fatalf("source projects: %+v", ps)
	}
	// conflict: the local alpha wins, the conflict is visible
	if ps["alpha"].Source != "local" || !strings.Contains(ps["alpha"].Conflict, "using the local one") {
		t.Fatalf("alpha: source=%s conflict=%q", ps["alpha"].Source, ps["alpha"].Conflict)
	}
	st := e.s.sourceStatus()
	if !st.Configured || st.Type != "git" || st.Ref != "main" || st.Version == "" || st.LastError != "" ||
		strings.Join(st.Conflicts, ",") != "alpha" || strings.Join(st.Projects, ",") != "beta,gama" {
		t.Fatalf("status: %+v", st)
	}
	v0 := ps["beta"].Version

	// a push becomes a new bundle on the next sync; a broken project keeps its last good version alone
	r.commit(map[string]string{
		"projects/beta/workflow.yaml": "steps:\n  - {id: gate2, type: approval}\n",
		"projects/gama/project.yaml":  "id: gama\nnot: [valid",
	})
	gen := e.s.projGen.Load()
	if err := e.s.syncSource(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	ps = e.info(t)
	if ps["beta"].Version == v0 || ps["beta"].Workflow[0].ID != "gate2" {
		t.Fatalf("beta not updated: %+v", ps["beta"])
	}
	if ps["gama"].Error == "" || ps["gama"].Version == "" {
		t.Fatalf("gama should keep its last good version with an error: %+v", ps["gama"])
	}
	if e.s.projGen.Load() == gen {
		t.Fatal("no projects notification after a change")
	}
	if st2 := e.s.sourceStatus(); st2.Version == st.Version || st2.LastChangeAt.IsZero() {
		t.Fatalf("status after change: %+v", st2)
	}

	// path missing in the new commit: error, previous version kept
	head := e.s.sourceStatus().Version
	r.commit(map[string]string{"projects": ""})
	if err := e.s.syncSource(t.Context(), false); err == nil || !strings.Contains(err.Error(), `path "projects" not found`) {
		t.Fatalf("missing path: %v", err)
	}
	if st := e.s.sourceStatus(); st.Version != head || st.LastError == "" {
		t.Fatalf("status after missing path: %+v", st)
	}
	if _, ok := e.s.bundle("beta"); !ok {
		t.Fatal("beta lost after a bad sync")
	}

	// back to good; then a corrupted checkout is cloned again
	r.commit(map[string]string{"projects/beta/project.yaml": projYAMLFor("beta"), "projects/beta/workflow.yaml": wfYAML})
	if err := e.s.syncSource(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if st := e.s.sourceStatus(); st.LastError != "" || strings.Join(st.Projects, ",") != "beta" {
		t.Fatalf("status after fix: %+v", st)
	}
	os.RemoveAll(filepath.Join(e.root, "data", "projects-source", "git", ".git", "objects"))
	r.commit(map[string]string{"projects/beta/workflow.yaml": "steps:\n  - {id: gate3, type: approval}\n"})
	if err := e.s.syncSource(t.Context(), false); err != nil {
		t.Fatalf("reclone: %v", err)
	}
	if b, _ := e.s.bundle("beta"); b.Workflows[b.Project.Workflow].Steps[0].ID != "gate3" {
		t.Fatal("reclone did not apply the new commit")
	}
}

func TestProjectsSourceGitBadRef(t *testing.T) {
	r := newGitRepo(t)
	r.commit(map[string]string{"projects/beta/project.yaml": projYAMLFor("beta"), "projects/beta/workflow.yaml": wfYAML})
	c := gitCfg(r.url())
	c.Ref = "nope"
	// the first sync fails: the server still starts, with the local projects only
	e, err := newSrcEnv(t, c, map[string]string{"alpha/project.yaml": projYAMLFor("alpha"), "alpha/workflow.yaml": wfYAML})
	if err != nil {
		t.Fatal(err)
	}
	ps := e.info(t)
	if len(ps) != 1 || ps["alpha"].Source != "local" {
		t.Fatalf("projects: %+v", ps)
	}
	st := e.s.sourceStatus()
	if st.LastError == "" || !strings.Contains(st.LastError, "git clone") || st.Version != "" {
		t.Fatalf("status: %+v", st)
	}
}

// TestProjectsSourceRestart: a restart reuses the checkout on disk (no sync
// in New) and a changed ref clones again.
func TestProjectsSourceRestart(t *testing.T) {
	r := newGitRepo(t)
	r.commit(map[string]string{"projects/beta/project.yaml": projYAMLFor("beta"), "projects/beta/workflow.yaml": wfYAML})
	e, err := newSrcEnv(t, gitCfg(r.url()), nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := e.s.cfg
	e.s.store.Close()
	s2, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if s2.src.booted || s2.src.src.root() == "" {
		t.Fatal("restart did not reuse the checkout")
	}
	if _, ok := s2.bundle("beta"); !ok {
		t.Fatal("beta not loaded from the checkout on restart")
	}
	s2.store.Close()
	r.git(r.work, "checkout", "--quiet", "-b", "other")
	r.commit(nil)
	r.git(r.work, "push", "--quiet", "origin", "other")
	cfg.ProjectsSource.Ref = "other"
	s3, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer s3.store.Close()
	if !s3.src.booted || s3.src.status().LastError != "" {
		t.Fatalf("ref change should clone again: %+v", s3.src.status())
	}
}

// TestProjectsSourceGitNoTokenLeak: the token only travels in the askpass
// env, never in argv, the git config, state files, logs, errors or the API.
func TestProjectsSourceGitNoTokenLeak(t *testing.T) {
	const tok = "ghp_SuperSecretToken1234567890"
	t.Setenv("T_SRC_TOKEN", tok)
	r := newGitRepo(t)
	r.commit(map[string]string{"projects/beta/project.yaml": projYAMLFor("beta"), "projects/beta/workflow.yaml": wfYAML})
	c := gitCfg("https://example.invalid/o/configs.git")
	c.Auth = &ProjectsSourceAuth{Token: "osenv:T_SRC_TOKEN"}
	c.Timeout = config.Duration(20 * time.Second)
	e, err := newSrcEnv(t, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	g := e.s.src.src.(*gitSource)
	cmd := g.command(t.Context(), g.base, tok, "fetch", "--depth", "1", "origin", "main")
	if strings.Contains(strings.Join(cmd.Args, " "), tok) {
		t.Fatalf("token in argv: %v", cmd.Args)
	}
	env := strings.Join(cmd.Env, "\n")
	for _, want := range []string{"GIT_ASKPASS=", "DROVER_ASKPASS=1", "DROVER_GIT_USER=x-access-token", "DROVER_GIT_PASS=" + tok,
		"GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "HOME=" + g.home} {
		if !strings.Contains(env, want) {
			t.Errorf("git env missing %q", want)
		}
	}
	// the network URL failed: the error and the status carry no token
	st := e.s.sourceStatus()
	if st.LastError == "" {
		t.Fatal("expected a failed first sync")
	}
	// a real clone (file:// ignores credentials, but the same env is used)
	g.url = r.url()
	if err := e.s.syncSource(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	// a git error that echoes the token is masked
	masked := e.s.src.mask("fatal: could not read Password for 'https://x-access-token:" + tok + "@github.com'")
	if strings.Contains(masked, tok) {
		t.Fatalf("mask: %s", masked)
	}
	e.s.src.record(fmt.Errorf("%s", masked), false, "", 0)
	var api protocol.ProjectsSourceStatus
	if _, err := e.admin.Do(t.Context(), "GET", "/api/projects/source", nil, &api); err != nil {
		t.Fatal(err)
	}
	apiJSON, _ := json.Marshal(api)
	var ps []protocol.ProjectInfo
	e.admin.Do(t.Context(), "GET", "/api/projects", nil, &ps)
	psJSON, _ := json.Marshal(ps)
	haystacks := map[string]string{"logs": e.logs.String(), "status": string(apiJSON), "projects": string(psJSON), "last_error": st.LastError}
	filepath.WalkDir(filepath.Join(e.root, "data", "projects-source"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && !strings.Contains(p, string(filepath.Separator)+"objects"+string(filepath.Separator)) {
			b, _ := os.ReadFile(p)
			haystacks[p] = string(b)
		}
		return nil
	})
	if _, ok := haystacks[filepath.Join(g.dir, ".git", "config")]; !ok {
		t.Fatal(".git/config not inspected")
	}
	for where, text := range haystacks {
		if strings.Contains(text, tok) {
			t.Errorf("token found in %s", where)
		}
	}
}

// ------------------------------------------------------------------ archive

type tarEntry struct {
	name, body string
	typ        byte
	link       string
}

func makeTarGz(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		h := &tar.Header{Name: e.name, Typeflag: typ, Mode: 0o644, Size: int64(len(e.body)), Linkname: e.link}
		if typ == tar.TypeXGlobalHeader {
			h = &tar.Header{Typeflag: typ, PAXRecords: map[string]string{"comment": "abc123"}}
		} else if typ != tar.TypeReg {
			h.Size = 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg {
			tw.Write([]byte(e.body))
		}
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func makeZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for n, c := range files {
		w, err := zw.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(c))
	}
	zw.Close()
	return buf.Bytes()
}

// archiveHost serves one archive body with an ETag and counts requests.
type archiveHost struct {
	mu       sync.Mutex
	body     []byte
	etag     string
	status   int
	hits     int
	notMod   int
	lastAuth string
}

func (a *archiveHost) set(body []byte, etag string) {
	a.mu.Lock()
	a.body, a.etag, a.status = body, etag, 0
	a.mu.Unlock()
}

func (a *archiveHost) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.hits++
	a.lastAuth = r.Header.Get("Authorization") + r.Header.Get("Private-Token")
	if a.status != 0 {
		http.Error(w, "nope", a.status)
		return
	}
	if a.etag != "" && r.Header.Get("If-None-Match") == a.etag {
		a.notMod++
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if a.etag != "" {
		w.Header().Set("ETag", a.etag)
	}
	w.Write(a.body)
}

func useTLS(t *testing.T, ts *httptest.Server) {
	old := archiveTransport
	archiveTransport = ts.Client().Transport
	t.Cleanup(func() { archiveTransport = old })
}

func githubTarball(t *testing.T, wf string) []byte {
	return makeTarGz(t, []tarEntry{
		{name: "pax_global_header", typ: tar.TypeXGlobalHeader},
		{name: "o-configs-abc123/", typ: tar.TypeDir},
		{name: "o-configs-abc123/projects/beta/project.yaml", body: projYAMLFor("beta")},
		{name: "o-configs-abc123/projects/beta/workflow.yaml", body: wf},
		{name: "o-configs-abc123/projects/beta/.env", body: "SECRET=1"},
	})
}

func TestProjectsSourceArchive(t *testing.T) {
	const tok = "glpat-ArchiveToken987654321"
	t.Setenv("T_ARCH_TOKEN", tok)
	host := &archiveHost{}
	host.set(githubTarball(t, wfYAML), `"v1"`)
	ts := httptest.NewTLSServer(host)
	defer ts.Close()
	useTLS(t, ts)
	c := &ProjectsSourceConfig{Type: "archive", URL: ts.URL + "/repos/o/configs/tarball/main?sig=QUERYSECRET", Path: "projects",
		Auth: &ProjectsSourceAuth{Token: "osenv:T_ARCH_TOKEN"}}
	e, err := newSrcEnv(t, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if host.lastAuth != "Bearer "+tok {
		t.Fatalf("auth header: %q", host.lastAuth)
	}
	ps := e.info(t)
	if ps["beta"].Source != "archive" || ps["beta"].Version == "" {
		t.Fatalf("projects: %+v", ps)
	}
	if b, _ := e.s.bundle("beta"); b.Files[".env"] != "" {
		t.Fatal(".env made it into the bundle")
	}
	st := e.s.sourceStatus()
	if st.Version != "v1" || strings.Contains(st.URL, "QUERYSECRET") || st.Ref != "" {
		t.Fatalf("status: %+v", st)
	}
	// 304: nothing changes
	if err := e.s.syncSource(t.Context(), false); err != nil || host.notMod != 1 {
		t.Fatalf("304: err=%v notMod=%d", err, host.notMod)
	}
	// a new version
	host.set(githubTarball(t, "steps:\n  - {id: gate2, type: approval}\n"), `"v2"`)
	if err := e.s.syncSource(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if b, _ := e.s.bundle("beta"); b.Workflows[b.Project.Workflow].Steps[0].ID != "gate2" {
		t.Fatal("new archive not applied")
	}
	// a corrupted file keeps the previous version
	host.set([]byte("\x1f\x8bnot really gzip"), `"v3"`)
	if err := e.s.syncSource(t.Context(), false); err == nil || !strings.Contains(err.Error(), "invalid archive") {
		t.Fatalf("corrupted: %v", err)
	}
	if st := e.s.sourceStatus(); st.Version != "v2" || st.LastError == "" {
		t.Fatalf("status after corrupted: %+v", st)
	}
	if b, _ := e.s.bundle("beta"); b.Workflows[b.Project.Workflow].Steps[0].ID != "gate2" {
		t.Fatal("corrupted archive replaced the last good version")
	}
	// 401: auth refused, no token
	host.mu.Lock()
	host.status = 401
	host.mu.Unlock()
	err = e.s.syncSource(t.Context(), false)
	if err == nil || !strings.Contains(err.Error(), "authentication refused") || strings.Contains(err.Error(), tok) || strings.Contains(err.Error(), "QUERYSECRET") {
		t.Fatalf("401: %v", err)
	}
	if strings.Contains(e.logs.String(), tok) || strings.Contains(e.logs.String(), "QUERYSECRET") {
		t.Fatal("token or signed query in the logs")
	}
	state, _ := os.ReadFile(filepath.Join(e.root, "data", "projects-source", "archive", "state.json"))
	if len(state) == 0 || bytes.Contains(state, []byte(tok)) || bytes.Contains(state, []byte("QUERYSECRET")) {
		t.Fatalf("state file: %s", state)
	}
	// no temp dirs left behind
	ents, _ := os.ReadDir(filepath.Join(e.root, "data", "projects-source", "archive"))
	for _, d := range ents {
		if d.Name() != "current" && d.Name() != "state.json" {
			t.Errorf("leftover %s", d.Name())
		}
	}
}

func TestProjectsSourceArchiveZipNoAuth(t *testing.T) {
	host := &archiveHost{}
	host.set(makeZip(t, map[string]string{"beta/project.yaml": projYAMLFor("beta"), "beta/workflow.yaml": wfYAML,
		"gama/project.yaml": projYAMLFor("gama"), "gama/workflow.yaml": wfYAML}), "")
	ts := httptest.NewTLSServer(host)
	defer ts.Close()
	useTLS(t, ts)
	e, err := newSrcEnv(t, &ProjectsSourceConfig{Type: "archive", URL: ts.URL + "/configs.bin?X-Amz-Signature=abc"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ps := e.info(t)
	if ps["beta"].Source != "archive" || ps["gama"].Source != "archive" || host.lastAuth != "" {
		t.Fatalf("projects: %+v auth=%q", ps, host.lastAuth)
	}
	if v := e.s.sourceStatus().Version; len(v) != 12 {
		t.Fatalf("version without ETag should be a short sha256: %q", v)
	}
	// same bytes again (no ETag): no change
	gen := e.s.projGen.Load()
	if err := e.s.syncSource(t.Context(), false); err != nil || e.s.projGen.Load() != gen {
		t.Fatalf("same archive: err=%v changed=%v", err, e.s.projGen.Load() != gen)
	}
}

// TestProjectsSourceArchiveRedirect: a custom auth header is not sent to
// another host on a redirect (GitHub's tarball goes to codeload).
func TestProjectsSourceArchiveRedirect(t *testing.T) {
	t.Setenv("T_ARCH_TOKEN", "redirect-token-123456")
	dl := &archiveHost{}
	dl.set(githubTarball(t, wfYAML), "")
	other := httptest.NewTLSServer(dl)
	defer other.Close()
	var firstAuth string
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstAuth = r.Header.Get("Private-Token")
		http.Redirect(w, r, other.URL+"/signed?token=sig", http.StatusFound)
	}))
	defer api.Close()
	useTLS(t, api)
	e, err := newSrcEnv(t, &ProjectsSourceConfig{Type: "archive", URL: api.URL + "/tarball", Path: "projects",
		Auth: &ProjectsSourceAuth{Token: "osenv:T_ARCH_TOKEN", Header: "PRIVATE-TOKEN", Scheme: ptrOf("")}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if firstAuth != "redirect-token-123456" {
		t.Fatalf("first host got %q", firstAuth)
	}
	if dl.lastAuth != "" {
		t.Fatalf("redirect target got the credential: %q", dl.lastAuth)
	}
	if _, ok := e.s.bundle("beta"); !ok {
		t.Fatalf("not loaded through the redirect: %+v", e.s.sourceStatus())
	}
}

func TestExtractArchiveSafety(t *testing.T) {
	try := func(data []byte) error {
		t.Helper()
		f, err := os.CreateTemp(t.TempDir(), "a")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		f.Write(data)
		return extractArchive(f, int64(len(data)), t.TempDir())
	}
	if err := try(makeTarGz(t, []tarEntry{{name: "../evil", body: "x"}})); err == nil || !strings.Contains(err.Error(), "..") {
		t.Errorf("tar slip: %v", err)
	}
	if err := try(makeTarGz(t, []tarEntry{{name: "/etc/evil", body: "x"}})); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Errorf("tar absolute: %v", err)
	}
	if err := try(makeZip(t, map[string]string{"a/../../evil": "x"})); err == nil {
		t.Error("zip slip accepted")
	}
	// symlinks / hard links / devices are skipped
	dst := t.TempDir()
	data := makeTarGz(t, []tarEntry{{name: "p/link", typ: tar.TypeSymlink, link: "/etc/passwd"}, {name: "p/hard", typ: tar.TypeLink, link: "p/f"},
		{name: "p/dev", typ: tar.TypeChar}, {name: "p/f", body: "ok"}})
	f, _ := os.CreateTemp(t.TempDir(), "a")
	f.Write(data)
	if err := extractArchive(f, int64(len(data)), dst); err != nil {
		t.Fatal(err)
	}
	f.Close()
	for _, n := range []string{"link", "hard", "dev"} {
		if _, err := os.Lstat(filepath.Join(dst, "p", n)); err == nil {
			t.Errorf("%s was extracted", n)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "p", "f")); string(b) != "ok" {
		t.Error("regular file missing")
	}
	// limits
	oldE, oldX := archiveMaxEntries, archiveMaxExtract
	defer func() { archiveMaxEntries, archiveMaxExtract = oldE, oldX }()
	archiveMaxEntries = 3
	if err := try(makeTarGz(t, []tarEntry{{name: "a", body: "1"}, {name: "b", body: "1"}, {name: "c", body: "1"}, {name: "d", body: "1"}})); err == nil || !strings.Contains(err.Error(), "entries") {
		t.Errorf("entries limit: %v", err)
	}
	archiveMaxEntries, archiveMaxExtract = oldE, 10
	if err := try(makeZip(t, map[string]string{"big": strings.Repeat("x", 11)})); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Errorf("size limit: %v", err)
	}
	if err := try([]byte("plain text")); err == nil || !strings.Contains(err.Error(), "unrecognized format") {
		t.Errorf("unknown format: %v", err)
	}
}

func TestProjectsSourceDownloadLimit(t *testing.T) {
	old := archiveMaxDownload
	archiveMaxDownload = 100
	defer func() { archiveMaxDownload = old }()
	host := &archiveHost{}
	host.set(bytes.Repeat([]byte("x"), 500), "")
	ts := httptest.NewTLSServer(host)
	defer ts.Close()
	useTLS(t, ts)
	e, err := newSrcEnv(t, &ProjectsSourceConfig{Type: "archive", URL: ts.URL + "/a"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if st := e.s.sourceStatus(); !strings.Contains(st.LastError, "limit") {
		t.Fatalf("status: %+v", st)
	}
}

// ------------------------------------------------------------------ API

func TestProjectsSourceAPI(t *testing.T) {
	r := newGitRepo(t)
	r.commit(map[string]string{"projects/beta/project.yaml": projYAMLFor("beta"), "projects/beta/workflow.yaml": wfYAML})
	e, err := newSrcEnv(t, gitCfg(r.url()), nil)
	if err != nil {
		t.Fatal(err)
	}
	anon := client.New(e.ts.URL, "nope-nope-nope-nope")
	if _, err := anon.ProjectsSource(t.Context()); err == nil {
		t.Fatal("GET /api/projects/source without admin accepted")
	}
	if _, err := anon.RefreshProjects(t.Context()); err == nil {
		t.Fatal("POST /api/projects/refresh without admin accepted")
	}
	wk := client.New(e.ts.URL, e.toks["T_SW1"])
	if _, err := wk.RefreshProjects(t.Context()); err == nil {
		t.Fatal("refresh with a worker token accepted")
	}
	st, err := e.admin.ProjectsSource(t.Context())
	if err != nil || !st.Configured || st.URL != r.url() || st.Version == "" {
		t.Fatalf("source: %+v %v", st, err)
	}
	// refresh applies a push at once and notifies the open streams
	r.commit(map[string]string{"projects/beta/workflow.yaml": "steps:\n  - {id: now, type: approval}\n"})
	sig, unsub := e.s.hub.Subscribe()
	defer unsub()
	st2, err := e.admin.RefreshProjects(t.Context())
	if err != nil || st2.Version == st.Version || st2.LastError != "" {
		t.Fatalf("refresh: %+v %v", st2, err)
	}
	if b, _ := e.s.bundle("beta"); b.Workflows[b.Project.Workflow].Steps[0].ID != "now" {
		t.Fatal("refresh did not apply the push")
	}
	select {
	case <-sig:
	case <-time.After(time.Second):
		t.Fatal("no notify after refresh")
	}
	// a failing sync answers 200 with last_error
	r.commit(map[string]string{"projects": ""})
	st3, err := e.admin.RefreshProjects(t.Context())
	if err != nil || st3.LastError == "" || st3.Version != st2.Version {
		t.Fatalf("failed refresh: %+v %v", st3, err)
	}
}

// TestProjectsSourceAbsent: without projects_source the routes still answer
// (configured=false) and projects are local.
func TestProjectsSourceAbsent(t *testing.T) {
	e := newProjEnv(t)
	st, err := e.admin.ProjectsSource(e.ctx)
	if err != nil || st.Configured {
		t.Fatalf("source: %+v %v", st, err)
	}
	if st, err = e.admin.RefreshProjects(e.ctx); err != nil || st.Configured {
		t.Fatalf("refresh: %+v %v", st, err)
	}
	if p := e.info(t); p.Source != "local" || p.Conflict != "" {
		t.Fatalf("info: %+v", p)
	}
}

// TestProjectsSourceErrorReport: a persisting sync error is reported once
// per distinct message, only after config_grace.
func TestProjectsSourceErrorReport(t *testing.T) {
	m := &sourceManager{reported: map[string]bool{}, st: protocol.ProjectsSourceStatus{Type: "git", URL: "u"}}
	if rep := m.record(fmt.Errorf("boom"), false, "", time.Hour); rep != nil {
		t.Fatal("reported before grace")
	}
	m.mu.Lock()
	m.st.ErrorSince = time.Now().Add(-2 * time.Hour)
	m.mu.Unlock()
	rep := m.record(fmt.Errorf("boom"), false, "", time.Hour)
	if rep == nil || rep.Op != "projects_source" || rep.Kind != reportProcess {
		t.Fatalf("rep = %+v", rep)
	}
	if m.record(fmt.Errorf("boom"), false, "", time.Hour) != nil {
		t.Fatal("reported twice")
	}
	if m.record(fmt.Errorf("other"), false, "", time.Hour) == nil {
		t.Fatal("a distinct error should be reported")
	}
	m.record(nil, true, "v", time.Hour)
	if st := m.status(); st.LastError != "" || !st.ErrorSince.IsZero() || st.LastChangeAt.IsZero() {
		t.Fatalf("status after success: %+v", st)
	}
}

// TestProjectsSourceGitSSHEnv: an ssh source pins the key and known_hosts
// (no new host key is ever accepted) and never sets the askpass helper.
func TestProjectsSourceGitSSHEnv(t *testing.T) {
	c := &ProjectsSourceConfig{Type: "git", URL: "git@github.com:o/r.git", Auth: &ProjectsSourceAuth{SSHKey: "/k/key", KnownHosts: "/k/kh"}}
	if err := c.validate(); err != nil {
		t.Fatal(err)
	}
	g, err := newGitSource(c, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env := strings.Join(g.env(""), "\n")
	want := "GIT_SSH_COMMAND=ssh -i '/k/key' -o IdentitiesOnly=yes -o UserKnownHostsFile='/k/kh' -o StrictHostKeyChecking=yes -o BatchMode=yes"
	if !strings.Contains(env, want) || strings.Contains(env, "GIT_ASKPASS") {
		t.Fatalf("env:\n%s", env)
	}
}

// TestProjectsStreamEvent: a refresh sends a bare "projects" message to the
// open dashboard streams.
func TestProjectsStreamEvent(t *testing.T) {
	e := newProjEnv(t)
	req, _ := http.NewRequestWithContext(t.Context(), "GET", e.ts.URL+"/api/stream", nil)
	req.Header.Set("Authorization", "Bearer "+strings.Repeat("a", 20))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	got, hello := make(chan bool, 1), make(chan struct{})
	go func() {
		buf := make([]byte, 4096)
		var acc string
		saidHello := false
		for {
			n, err := res.Body.Read(buf)
			acc += string(buf[:n])
			if !saidHello && strings.Contains(acc, "event: hello") {
				saidHello = true
				close(hello)
			}
			if strings.Contains(acc, "event: projects") {
				got <- true
				return
			}
			if err != nil {
				got <- false
				return
			}
		}
	}()
	select {
	case <-hello:
	case <-time.After(3 * time.Second):
		t.Fatal("no hello on the stream")
	}
	if _, err := e.admin.RefreshProjects(e.ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case ok := <-got:
		if !ok {
			t.Fatal("stream ended without a projects message")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no projects message on the stream")
	}
}

// A symlink committed to the configs repo never pulls a server file into the
// bundle.
func TestProjectsSourceGitSymlink(t *testing.T) {
	const secret = "TOP-SECRET-SERVER-FILE-CONTENT"
	outside := filepath.Join(t.TempDir(), "admin.token")
	writeFile(t, outside, secret)
	r := newGitRepo(t)
	r.commit(map[string]string{"projects/beta/project.yaml": projYAMLFor("beta"), "projects/beta/workflow.yaml": wfYAML})
	e, err := newSrcEnv(t, gitCfg(r.url()), nil)
	if err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		b, ok := e.s.bundle("beta")
		if !ok || b.Files["prompts/x.md"] != outside {
			t.Fatalf("symlink should be a plain file with the target path: %+v", e.info(t)["beta"])
		}
		for name, c := range b.Files {
			if strings.Contains(c, secret) {
				t.Fatalf("%s leaks the file outside the repo", name)
			}
		}
	}
	link := filepath.Join(r.work, "projects", "beta", "prompts", "x.md")
	os.MkdirAll(filepath.Dir(link), 0o700)
	if err := os.Symlink(outside, link); err != nil {
		t.Skip("no symlinks:", err)
	}
	r.commit(nil)
	if err := e.s.syncSource(t.Context(), false); err != nil { // fetch + reset
		t.Fatal(err)
	}
	check()
	os.RemoveAll(filepath.Join(e.root, "data", "projects-source", "git"))
	if err := e.s.syncSource(t.Context(), false); err != nil { // clone
		t.Fatal(err)
	}
	check()
}

// A checkout that resolves HEAD but cannot fetch is cloned again.
func TestProjectsSourceGitRecloneAfterFetchFailures(t *testing.T) {
	r := newGitRepo(t)
	r.commit(map[string]string{"projects/beta/project.yaml": projYAMLFor("beta"), "projects/beta/workflow.yaml": wfYAML})
	e, err := newSrcEnv(t, gitCfg(r.url()), nil)
	if err != nil {
		t.Fatal(err)
	}
	r.git(filepath.Join(e.root, "data", "projects-source", "git"), "remote", "set-url", "origin", "file:///does/not/exist")
	gen := e.s.projGen.Load()
	for i := range maxFetchFails {
		if err := e.s.syncSource(t.Context(), false); err == nil {
			t.Fatalf("sync %d should fail", i)
		}
	}
	if n := e.s.projGen.Load() - gen; n != 1 {
		t.Fatalf("a persisting error notified %d times", n)
	}
	if err := e.s.syncSource(t.Context(), false); err != nil {
		t.Fatalf("no reclone: %v", err)
	}
	if e.s.projGen.Load()-gen != 2 {
		t.Fatal("recovery did not notify")
	}
}

// blockingSource holds its first fetch until released.
type blockingSource struct {
	projSource
	calls            atomic.Int32
	started, release chan struct{}
}

func (b *blockingSource) fetch(context.Context, string) (func(context.Context) (bool, error), error) {
	if b.calls.Add(1) == 1 {
		close(b.started)
		<-b.release
		return nil, errors.New("stale failure")
	}
	return nil, nil
}

// A refresh that arrives during a sync runs one more after it.
func TestProjectsSourceRefreshDuringSync(t *testing.T) {
	r := newGitRepo(t)
	r.commit(map[string]string{"projects/beta/project.yaml": projYAMLFor("beta"), "projects/beta/workflow.yaml": wfYAML})
	e, err := newSrcEnv(t, gitCfg(r.url()), nil)
	if err != nil {
		t.Fatal(err)
	}
	b := &blockingSource{projSource: e.s.src.src, started: make(chan struct{}), release: make(chan struct{})}
	e.s.src.src = b
	tick, refresh := make(chan error), make(chan error)
	go func() { tick <- e.s.syncSource(context.Background(), false) }()
	<-b.started
	go func() { refresh <- e.s.syncSource(context.Background(), true) }()
	time.Sleep(100 * time.Millisecond) // let the refresh queue behind the ticker
	close(b.release)
	if err := <-tick; err == nil {
		t.Fatal("ticker sync should fail")
	}
	if err := <-refresh; err != nil || b.calls.Load() != 2 {
		t.Fatalf("refresh: err=%v fetches=%d", err, b.calls.Load())
	}
}

// A hanging source delays New by sourceBootTimeout only, and temp files of a
// killed sync are removed at boot.
func TestProjectsSourceBoot(t *testing.T) {
	old := sourceBootTimeout
	sourceBootTimeout = 200 * time.Millisecond
	defer func() { sourceBootTimeout = old }()
	ts := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer ts.Close()
	useTLS(t, ts)
	start := time.Now()
	e, err := newSrcEnv(t, &ProjectsSourceConfig{Type: "archive", URL: ts.URL + "/a"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 10*time.Second || e.s.src.booted || e.s.sourceStatus().LastError == "" {
		t.Fatalf("boot took %s, booted=%v, status %+v", d, e.s.src.booted, e.s.sourceStatus())
	}
	base := filepath.Join(e.root, "data", "projects-source")
	left := []string{"git-tmp-1/f", "archive/extract-1/f", "archive/download-1"}
	for _, p := range left {
		writeFile(t, filepath.Join(base, p), "x")
	}
	removeSourceLeftovers(base)
	for _, p := range []string{"git-tmp-1", "archive/extract-1", "archive/download-1"} {
		if _, err := os.Stat(filepath.Join(base, p)); !os.IsNotExist(err) {
			t.Errorf("%s not removed", p)
		}
	}
}
