//go:build unix

package worker

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/server"

	_ "modernc.org/sqlite"
)

const (
	fakeToken     = "sk-ant-oat01-TESTTOKEN_abc-123"
	fakeGoodCode  = "good#state-xyz"
	fakeAuthURL   = "https://claude.ai/oauth/authorize?code=true&state=fake"
	fakeLoginBody = `#!/bin/sh
echo $$ > "$FAKE_LOGIN_DIR/pid"
n=$(cat "$FAKE_LOGIN_DIR/runs" 2>/dev/null || echo 0); echo $((n+1)) > "$FAKE_LOGIN_DIR/runs"
pwd > "$FAKE_LOGIN_DIR/cwd"
echo "$CLAUDE_CONFIG_DIR" > "$FAKE_LOGIN_DIR/config_dir"
printf 'Welcome\033[9Gto\033[12GClaude\033[19GCode\r\n'
if [ "$1" = "/login" ]; then
  printf ' \342\235\257 No, exit\r\n   Yes, I trust this folder\r\n'
  read -r trust
  printf 'Select login method:\r\n 1. Claude account\r\n'
  read -r method
fi
if [ -f "$FAKE_LOGIN_DIR/nourl" ]; then sleep 30; exit 0; fi
printf '\033]11;?\007\033[2GBrowser\033[10Gdidn'"'"'t\033[17Gopen?\r\n'
if [ -f "$FAKE_LOGIN_DIR/split" ]; then
  printf 'https://claude.ai/oauth/auth'; sleep 1; printf 'orize?code=true&state=fake\r\n'
else
  printf '\033]8;id=x;` + fakeAuthURL + `\007` + fakeAuthURL + `\033]8;;\007\r\n'
fi
printf '\033[2GPaste\033[8Gcode\033[13Ghere\033[18Gif\033[21Gprompted\r\n\033[2G> '
read -r code
if [ "$code" = "` + fakeGoodCode + `" ]; then
  if [ "$1" = "/login" ]; then
    printf '\033[2GLogin\033[8Gsuccessful\r\n'
    read -r cmd
    echo "$cmd" > "$FAKE_LOGIN_DIR/exit"
    exit 0
  fi
  printf '\033[2G\342\234\223 Long-lived authentication token created:\r\n\r\n\033[2G'
  if [ -f "$FAKE_LOGIN_DIR/split" ]; then
    printf 'sk-ant-oat01-TEST'; sleep 1; printf 'TOKEN_abc-123\r\n'
  else
    printf '` + fakeToken + `\r\n'
  fi
  exit 0
fi
printf '\033[4GOAuth error: That code wasn'"'"'t accepted.\r\n\033[2GPress\033[8GEnter\033[14Gto\033[17Gretry\r\n'
read -r again
exit 1
`
)

type recordingHandler struct {
	mu     sync.Mutex
	bodies []string
	next   http.Handler
}

func (h *recordingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	data, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(data))
	h.mu.Lock()
	h.bodies = append(h.bodies, r.Method+" "+r.URL.String()+" "+string(data))
	h.mu.Unlock()
	h.next.ServeHTTP(w, r)
}

func (h *recordingHandler) all() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.bodies, "\n")
}

type loginE2E struct {
	root, fake, data string
	w                *Worker
	admin            *client.Client
	rec              *recordingHandler
	srvLog, wkLog    *syncBuffer
}

func writeTestFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func newLoginE2E(t *testing.T, tune func(*loginLimits)) *loginE2E {
	t.Helper()
	root := t.TempDir()
	e := &loginE2E{root: root, fake: filepath.Join(root, "fake"), data: filepath.Join(root, "wk"), srvLog: &syncBuffer{}, wkLog: &syncBuffer{}}
	bin := filepath.Join(root, "bin", "claude")
	writeTestFile(t, bin, fakeLoginBody, 0o700)
	os.MkdirAll(e.fake, 0o700)
	t.Setenv("FAKE_LOGIN_DIR", e.fake)
	for id, extra := range map[string]string{"acme": "oauth_token: secret:CLAUDE_OAUTH_TOKEN, ", "beta": ""} {
		dir := filepath.Join(root, "projects", id)
		writeTestFile(t, filepath.Join(dir, "project.yaml"), "id: "+id+"\nhosts: [wk]\ntracker: {type: none}\n"+
			"ai: {provider: claude-code, "+extra+"binary: \""+bin+"\"}\n"+
			"repos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]\n", 0o600)
		writeTestFile(t, filepath.Join(dir, "workflow.yaml"), "steps:\n  - {id: gate, type: approval}\n", 0o600)
	}
	adminTok, wTok := strings.Repeat("p", 20), strings.Repeat("q", 20)
	t.Setenv("T_LOGIN_ADMIN", adminTok)
	t.Setenv("T_LOGIN_WK", wTok)
	srv, err := server.New(&server.Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_LOGIN_ADMIN", Workers: map[string]string{"wk": "osenv:T_LOGIN_WK"}},
		slog.New(slog.NewTextHandler(e.srvLog, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		t.Fatal(err)
	}
	e.rec = &recordingHandler{next: srv.Handler()}
	ts := httptest.NewServer(e.rec)
	t.Cleanup(func() {
		ts.CloseClientConnections()
		ts.Close()
	})
	e.admin = client.New(ts.URL, adminTok)
	e.w = newWorker(&Config{Server: ts.URL, Name: "wk", DataDir: e.data, Capacity: 1, HeartbeatInterval: 100 * time.Millisecond,
		ResultBackoff: 10 * time.Millisecond}, client.New(ts.URL, wTok), slog.New(slog.NewTextHandler(e.wkLog, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if tune != nil {
		tune(&e.w.loginLim)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		e.w.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return e
}

func (e *loginE2E) waitStatus(t *testing.T, id string, want ...string) protocol.RemoteLogin {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	var l protocol.RemoteLogin
	for time.Now().Before(deadline) {
		var err error
		if l, err = e.admin.Login(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		for _, s := range want {
			if l.Status == s {
				return l
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("login %s is %+v, want %v\nworker log:\n%s", id, l, want, e.wkLog.String())
	return l
}

func (e *loginE2E) start(t *testing.T, project, mode string) protocol.RemoteLogin {
	t.Helper()
	c, err := e.admin.CreateLogin(context.Background(), "wk", project, mode)
	if err != nil {
		t.Fatal(err)
	}
	return e.waitStatus(t, c.LoginID, protocol.LoginAwaitingCode)
}

func (e *loginE2E) fakePid(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.fake, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func waitGone(t *testing.T, pid int, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("fake claude %d still alive", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (e *loginE2E) assertNoLeak(t *testing.T, values ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(e.root, "data", "drover.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var rows strings.Builder
	r, err := db.Query(`SELECT id, worker_id, project, mode, status, IFNULL(url,''), IFNULL(code,''), IFNULL(error,''), IFNULL(warning,'') FROM remote_logins`)
	if err != nil {
		t.Fatal(err)
	}
	for r.Next() {
		var cols [9]string
		r.Scan(&cols[0], &cols[1], &cols[2], &cols[3], &cols[4], &cols[5], &cols[6], &cols[7], &cols[8])
		rows.WriteString(strings.Join(cols[:], "|") + "\n")
	}
	r.Close()
	list, _, _ := e.admin.GetRaw(context.Background(), "/api/logins", 1<<20)
	for _, v := range values {
		for what, s := range map[string]string{"database": rows.String(), "server log": e.srvLog.String(), "worker log": e.wkLog.String(), "api": string(list)} {
			if strings.Contains(s, v) {
				t.Errorf("%q found in %s:\n%s", v, what, s)
			}
		}
	}
}

func TestRemoteLoginSetupToken(t *testing.T) {
	e := newLoginE2E(t, nil)
	envPath := secrets.File(e.data, "acme")
	writeTestFile(t, envPath, "# keep me\nT=tok\nCLAUDE_OAUTH_TOKEN=old\nOTHER=1\n", 0o600)
	l := e.start(t, "acme", "")
	if l.URL != fakeAuthURL || l.Mode != protocol.LoginModeSetupToken {
		t.Fatalf("awaiting %+v", l)
	}
	e.w.syncLogins(context.Background(), []protocol.LoginJob{{ID: l.ID, Project: "acme", Mode: l.Mode}, {ID: l.ID, Project: "acme", Mode: l.Mode}})
	if err := e.admin.SendLoginCode(context.Background(), l.ID, " "+fakeGoodCode+"\n"); err != nil {
		t.Fatal(err)
	}
	l = e.waitStatus(t, l.ID, protocol.LoginSucceeded, protocol.LoginFailed)
	if l.Status != protocol.LoginSucceeded || l.Warning != "" || l.Error != "" {
		t.Fatalf("result %+v\n%s", l, e.wkLog.String())
	}
	data, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "# keep me\nT=tok\nCLAUDE_OAUTH_TOKEN="+fakeToken+"\nOTHER=1\n" {
		t.Fatalf(".env:\n%s", data)
	}
	if st, _ := os.Stat(envPath); st.Mode().Perm() != 0o600 {
		t.Fatalf(".env mode %o", st.Mode().Perm())
	}
	sec, _ := e.w.redactor("acme")
	if v, _ := sec.Resolve("secret:CLAUDE_OAUTH_TOKEN"); v != fakeToken {
		t.Fatal("secrets not reloaded after the login")
	}
	if runs, _ := os.ReadFile(filepath.Join(e.fake, "runs")); strings.TrimSpace(string(runs)) != "1" {
		t.Fatalf("claude ran %s times", runs)
	}
	cfgDir, _ := os.ReadFile(filepath.Join(e.fake, "config_dir"))
	if cwd, _ := os.ReadFile(filepath.Join(e.fake, "cwd")); strings.TrimSpace(string(cwd)) != strings.TrimSpace(string(cfgDir)) ||
		!strings.HasPrefix(string(cfgDir), e.data) {
		t.Fatalf("cwd %s, config dir %s", cwd, cfgDir)
	}
	waitGone(t, e.fakePid(t), 5*time.Second)
	if strings.Contains(e.rec.all(), fakeToken) {
		t.Fatalf("token sent to the server:\n%s", e.rec.all())
	}
	e.assertNoLeak(t, fakeToken, fakeGoodCode)

	os.Remove(filepath.Join(e.fake, "runs"))
	l = e.start(t, "beta", protocol.LoginModeSetupToken)
	e.admin.SendLoginCode(context.Background(), l.ID, fakeGoodCode)
	l = e.waitStatus(t, l.ID, protocol.LoginSucceeded, protocol.LoginFailed)
	if l.Status != protocol.LoginSucceeded || l.Warning != loginWarnOAuthRef {
		t.Fatalf("beta %+v", l)
	}
	if data, _ := os.ReadFile(secrets.File(e.data, "beta")); string(data) != "CLAUDE_OAUTH_TOKEN="+fakeToken+"\n" {
		t.Fatalf("new .env:\n%s", data)
	}
}

func TestRemoteLoginWrongCode(t *testing.T) {
	e := newLoginE2E(t, nil)
	l := e.start(t, "acme", "")
	pid := e.fakePid(t)
	e.admin.SendLoginCode(context.Background(), l.ID, "wrong#code-value")
	l = e.waitStatus(t, l.ID, protocol.LoginSucceeded, protocol.LoginFailed)
	if l.Status != protocol.LoginFailed || l.Error != loginMsgRejected {
		t.Fatalf("result %+v", l)
	}
	waitGone(t, pid, 10*time.Second)
	if _, err := os.Stat(secrets.File(e.data, "acme")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf(".env written after a rejected code: %v", err)
	}
	e.assertNoLeak(t, "wrong#code-value")
}

func TestRemoteLoginCancel(t *testing.T) {
	e := newLoginE2E(t, nil)
	l := e.start(t, "acme", "")
	pid := e.fakePid(t)
	if err := e.admin.CancelLogin(context.Background(), l.ID); err != nil {
		t.Fatal(err)
	}
	waitGone(t, pid, 10*time.Second)
	if l = e.waitStatus(t, l.ID, protocol.LoginCancelled); l.Error != "" {
		t.Fatalf("cancelled %+v", l)
	}
}

func TestRemoteLoginTimeout(t *testing.T) {
	e := newLoginE2E(t, func(l *loginLimits) { l.total, l.grace = 3*time.Second, 500*time.Millisecond })
	l := e.start(t, "acme", "")
	pid := e.fakePid(t)
	l = e.waitStatus(t, l.ID, protocol.LoginFailed, protocol.LoginSucceeded)
	if l.Error != loginMsgTimeout {
		t.Fatalf("result %+v", l)
	}
	waitGone(t, pid, 5*time.Second)
}

func TestRemoteLoginNoURL(t *testing.T) {
	e := newLoginE2E(t, func(l *loginLimits) { l.url, l.grace = time.Second, 500*time.Millisecond })
	writeTestFile(t, filepath.Join(e.fake, "nourl"), "", 0o600)
	c, err := e.admin.CreateLogin(context.Background(), "wk", "acme", "")
	if err != nil {
		t.Fatal(err)
	}
	l := e.waitStatus(t, c.LoginID, protocol.LoginFailed, protocol.LoginSucceeded)
	if l.Error != loginMsgNoURL || l.URL != "" {
		t.Fatalf("result %+v", l)
	}
	waitGone(t, e.fakePid(t), 5*time.Second)
}

func TestRemoteLoginInteractive(t *testing.T) {
	e := newLoginE2E(t, nil)
	l := e.start(t, "acme", protocol.LoginModeLogin)
	if l.URL != fakeAuthURL {
		t.Fatalf("awaiting %+v", l)
	}
	e.admin.SendLoginCode(context.Background(), l.ID, fakeGoodCode)
	l = e.waitStatus(t, l.ID, protocol.LoginSucceeded, protocol.LoginFailed)
	if l.Status != protocol.LoginSucceeded || l.Warning != "" {
		t.Fatalf("result %+v\n%s", l, e.wkLog.String())
	}
	if cmd, _ := os.ReadFile(filepath.Join(e.fake, "exit")); strings.TrimSpace(string(cmd)) != "/exit" {
		t.Fatalf("claude got %q instead of /exit", cmd)
	}
	if _, err := os.Stat(secrets.File(e.data, "acme")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf(".env written by /login: %v", err)
	}
}

func TestRemoteLoginSplitOutput(t *testing.T) {
	e := newLoginE2E(t, nil)
	writeTestFile(t, filepath.Join(e.fake, "split"), "", 0o600)
	l := e.start(t, "acme", "")
	if l.URL != fakeAuthURL {
		t.Fatalf("url cut short: %q", l.URL)
	}
	e.admin.SendLoginCode(context.Background(), l.ID, fakeGoodCode)
	l = e.waitStatus(t, l.ID, protocol.LoginSucceeded, protocol.LoginFailed)
	if l.Status != protocol.LoginSucceeded {
		t.Fatalf("result %+v\n%s", l, e.wkLog.String())
	}
	if data, _ := os.ReadFile(secrets.File(e.data, "acme")); string(data) != "CLAUDE_OAUTH_TOKEN="+fakeToken+"\n" {
		t.Fatalf(".env:\n%s", data)
	}
}
