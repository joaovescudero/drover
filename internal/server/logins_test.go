package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/protocol"

	_ "modernc.org/sqlite"
)

const loginTestCode = "c0de-SECRET-value#state-xyz"

type loginEnv struct {
	*pairEnv
	rec *bodyRecorder
}

func newLoginEnv(t *testing.T) *loginEnv {
	t.Helper()
	root := t.TempDir()
	writePairProject(t, root, "acme", "hosts: [w1, w2]\n")
	writePairProject(t, root, "beta", "hosts: [w2]\n")
	writePairProject(t, root, "scripted", "hosts: [w1]\nai: {provider: command, command: [\"true\"]}\n")
	t.Setenv("T_LG_ADMIN", strings.Repeat("a", 20))
	workers := map[string]string{}
	for _, w := range []string{"w1", "w2"} {
		env := "T_LG_" + strings.ToUpper(w)
		t.Setenv(env, strings.Repeat(w[1:], 20))
		workers[w] = "osenv:" + env
	}
	e := &pairEnv{root: root, logs: &syncBuffer{}, cfg: &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_LG_ADMIN", Workers: workers}}
	s, err := New(e.cfg, slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		t.Fatal(err)
	}
	s.opts.leaseWait = 2 * time.Second
	e.s, e.ts = s, httptest.NewServer(s.routes())
	e.admin = client.New(e.ts.URL, strings.Repeat("a", 20))
	t.Cleanup(e.stop)
	le := &loginEnv{pairEnv: e, rec: &bodyRecorder{next: http.DefaultTransport}}
	le.admin.HTTP = &http.Client{Transport: le.rec}
	return le
}

func (e *loginEnv) worker(id string) *client.Client {
	c := client.New(e.ts.URL, strings.Repeat(id[1:], 20))
	c.HTTP = &http.Client{Transport: e.rec}
	return c
}

func statusOf(err error) int {
	var se *client.StatusError
	if errors.As(err, &se) {
		return se.Code
	}
	return 0
}

func (e *loginEnv) create(t *testing.T, worker, project, mode string) protocol.LoginCreated {
	t.Helper()
	l, err := e.admin.CreateLogin(context.Background(), worker, project, mode)
	if err != nil {
		t.Fatalf("create login: %v", err)
	}
	return l
}

func TestLoginAdminValidation(t *testing.T) {
	e := newLoginEnv(t)
	ctx := context.Background()
	for _, c := range []struct {
		worker, project, mode string
		code                  int
	}{
		{"ghost", "acme", "", 404},
		{"w1", "nope", "", 404},
		{"w1", "scripted", "", 400},
		{"w1", "acme", "browser", 400},
		{"w1", "beta", "", 403},
	} {
		if _, err := e.admin.CreateLogin(ctx, c.worker, c.project, c.mode); statusOf(err) != c.code {
			t.Errorf("%s/%s mode=%q: %v, want %d", c.worker, c.project, c.mode, err, c.code)
		}
	}
	l := e.create(t, "w1", "acme", "")
	if l.Status != protocol.LoginPending || l.LoginID == "" || l.ExpiresAt.IsZero() {
		t.Fatalf("created %+v", l)
	}
	var conflict struct {
		LoginID string `json:"login_id"`
	}
	_, err := e.admin.Do(ctx, "POST", "/api/workers/w1/projects/acme/login", protocol.LoginStart{Mode: protocol.LoginModeLogin}, &conflict)
	if statusOf(err) != 409 {
		t.Fatalf("second login: %v", err)
	}
	req, _ := http.NewRequest("POST", e.ts.URL+"/api/workers/w1/projects/acme/login", nil)
	req.Header.Set("Authorization", "Bearer "+strings.Repeat("a", 20))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		LoginID string `json:"login_id"`
	}
	if resp.StatusCode != 409 || decodeBody(resp, &body) != nil || body.LoginID != l.LoginID {
		t.Fatalf("409 body: %d %+v", resp.StatusCode, body)
	}
	got, err := e.admin.Login(ctx, l.LoginID)
	if err != nil || got.Mode != protocol.LoginModeSetupToken || got.Worker != "w1" || got.Project != "acme" {
		t.Fatalf("get %+v %v", got, err)
	}
	if _, err := e.admin.Login(ctx, "nope"); statusOf(err) != 404 {
		t.Fatalf("missing: %v", err)
	}
	if err := e.admin.SendLoginCode(ctx, l.LoginID, "early"); statusOf(err) != 409 {
		t.Fatalf("code while pending: %v", err)
	}
	if err := e.admin.CancelLogin(ctx, "nope"); statusOf(err) != 404 {
		t.Fatalf("cancel missing: %v", err)
	}
	if err := e.admin.CancelLogin(ctx, l.LoginID); err != nil {
		t.Fatal(err)
	}
	if err := e.admin.CancelLogin(ctx, l.LoginID); statusOf(err) != 409 {
		t.Fatalf("cancel twice: %v", err)
	}
	e.create(t, "w2", "acme", protocol.LoginModeLogin)
	if ls, err := e.admin.Logins(ctx, "w2", ""); err != nil || len(ls) != 1 || ls[0].Mode != protocol.LoginModeLogin {
		t.Fatalf("filtered list %+v %v", ls, err)
	}
	if ls, _ := e.admin.Logins(ctx, "", "acme"); len(ls) != 2 || ls[0].Worker != "w2" {
		t.Fatalf("list order %+v", ls)
	}
	data, _, err := e.admin.GetRaw(ctx, "/api/logins?worker=none", 1<<10)
	if err != nil || strings.TrimSpace(string(data)) != "[]" {
		t.Fatalf("empty list %q %v", data, err)
	}
}

func TestLoginWorkerFlow(t *testing.T) {
	e := newLoginEnv(t)
	ctx := context.Background()
	l := e.create(t, "w1", "acme", "")
	e.create(t, "w2", "beta", "")
	var hb protocol.HeartbeatResponse
	if _, err := e.worker("w1").Do(ctx, "POST", "/api/worker/heartbeat", protocol.HeartbeatRequest{}, &hb); err != nil {
		t.Fatal(err)
	}
	if len(hb.Logins) != 1 || hb.Logins[0] != (protocol.LoginJob{ID: l.LoginID, Project: "acme", Mode: protocol.LoginModeSetupToken}) {
		t.Fatalf("heartbeat logins %+v", hb.Logins)
	}
	w1, w2 := e.worker("w1"), e.worker("w2")
	if err := w2.StartLogin(ctx, l.LoginID); statusOf(err) != 403 {
		t.Fatalf("start by another worker: %v", err)
	}
	if err := w1.StartLogin(ctx, "nope"); statusOf(err) != 403 {
		t.Fatalf("start missing: %v", err)
	}
	if _, err := w2.PollLogin(ctx, l.LoginID); statusOf(err) != 403 {
		t.Fatalf("poll by another worker: %v", err)
	}
	if err := w1.StartLogin(ctx, l.LoginID); err != nil {
		t.Fatal(err)
	}
	if err := w1.StartLogin(ctx, l.LoginID); statusOf(err) != 409 {
		t.Fatalf("start twice: %v", err)
	}
	hb = protocol.HeartbeatResponse{}
	e.worker("w1").Do(ctx, "POST", "/api/worker/heartbeat", protocol.HeartbeatRequest{}, &hb)
	if len(hb.Logins) != 0 {
		t.Fatalf("started login still delivered: %+v", hb.Logins)
	}
	for _, bad := range []string{"http://claude.ai/x", "https://", "https://claude.ai/" + strings.Repeat("x", 2048), "https://claude.ai/a b"} {
		if err := w1.SetLoginURL(ctx, l.LoginID, bad); statusOf(err) != 400 {
			t.Errorf("url %.40q: %v", bad, err)
		}
	}
	start := time.Now()
	if p, err := w1.PollLogin(ctx, l.LoginID); err != nil || p.Status != protocol.LoginStarting || p.Code != "" || time.Since(start) < time.Second {
		t.Fatalf("idle poll %+v %v after %s", p, err, time.Since(start))
	}
	const authURL = "https://claude.ai/oauth/authorize?state=abc"
	if err := w1.SetLoginURL(ctx, l.LoginID, authURL); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.admin.Login(ctx, l.LoginID); got.Status != protocol.LoginAwaitingCode || got.URL != authURL {
		t.Fatalf("awaiting %+v", got)
	}
	for _, bad := range []string{"", "   ", "a\nb", "a\x00b", strings.Repeat("c", 513)} {
		if err := e.admin.SendLoginCode(ctx, l.LoginID, bad); statusOf(err) != 400 {
			t.Errorf("code %.20q: %v", bad, err)
		}
	}
	polled := make(chan protocol.LoginPoll, 1)
	go func() {
		p, err := w1.PollLogin(ctx, l.LoginID)
		if err != nil {
			t.Error(err)
		}
		polled <- p
	}()
	time.Sleep(200 * time.Millisecond)
	if err := e.admin.SendLoginCode(ctx, l.LoginID, "  "+loginTestCode+"\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-polled:
		if p.Code != loginTestCode || p.Status != protocol.LoginVerifying {
			t.Fatalf("poll %+v", p)
		}
	case <-time.After(time.Second):
		t.Fatal("long-poll not woken by the code")
	}
	if code := e.storedLoginCode(t, l.LoginID); code.Valid {
		t.Fatal("code kept in the database after the worker read it")
	}
	if p, _ := w1.PollLogin(ctx, l.LoginID); p.Code != "" {
		t.Fatal("code delivered twice")
	}
	if got, _ := e.admin.Login(ctx, l.LoginID); got.Status != protocol.LoginVerifying {
		t.Fatalf("verifying %+v", got)
	}
	if err := e.admin.SendLoginCode(ctx, l.LoginID, "again#x"); statusOf(err) != 409 {
		t.Fatalf("code while verifying: %v", err)
	}
	res := protocol.LoginResult{OK: true, Warning: "set ai.oauth_token"}
	if _, err := w1.Do(ctx, "POST", client.LoginResultPath(l.LoginID), res, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := w1.Do(ctx, "POST", client.LoginResultPath(l.LoginID), res, nil); statusOf(err) != 409 {
		t.Fatalf("result twice: %v", err)
	}
	if got, _ := e.admin.Login(ctx, l.LoginID); got.Status != protocol.LoginSucceeded || got.Warning != "set ai.oauth_token" {
		t.Fatalf("succeeded %+v", got)
	}
	e.assertNoCode(t)
}

func TestLoginCancelWakesPoll(t *testing.T) {
	e := newLoginEnv(t)
	ctx := context.Background()
	l := e.create(t, "w1", "acme", "")
	w1 := e.worker("w1")
	if err := w1.StartLogin(ctx, l.LoginID); err != nil {
		t.Fatal(err)
	}
	polled := make(chan protocol.LoginPoll, 1)
	go func() {
		p, _ := w1.PollLogin(ctx, l.LoginID)
		polled <- p
	}()
	time.Sleep(200 * time.Millisecond)
	if err := e.admin.CancelLogin(ctx, l.LoginID); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-polled:
		if p.Status != protocol.LoginCancelled {
			t.Fatalf("poll %+v", p)
		}
	case <-time.After(time.Second):
		t.Fatal("long-poll not woken by the cancel")
	}
	if _, err := w1.Do(ctx, "POST", client.LoginResultPath(l.LoginID), protocol.LoginResult{Error: "cancelled"}, nil); statusOf(err) != 409 {
		t.Fatalf("result after cancel: %v", err)
	}
}

func TestLoginExpiresUnclaimed(t *testing.T) {
	e := newLoginEnv(t)
	ctx := context.Background()
	now := time.Now()
	e.s.opts.now = func() time.Time { return now }
	l := e.create(t, "w1", "acme", "")
	now = now.Add(protocol.LoginClaimTimeout + time.Second)
	e.s.gcLogins(now)
	if got, _ := e.admin.Login(ctx, l.LoginID); got.Status != protocol.LoginExpired {
		t.Fatalf("unclaimed %+v", got)
	}
	if err := e.worker("w1").StartLogin(ctx, l.LoginID); statusOf(err) != 409 {
		t.Fatalf("late start: %v", err)
	}
	if !strings.Contains(e.logs.String(), "remote logins expired") {
		t.Fatalf("logs:\n%s", e.logs.String())
	}
}

func TestLoginRemovedProjectForbidden(t *testing.T) {
	e := newLoginEnv(t)
	ctx := context.Background()
	l := e.create(t, "w2", "acme", "")
	writePairProject(t, e.root, "acme", "hosts: [w1]\n")
	e.s.reloadProjects()
	var hb protocol.HeartbeatResponse
	e.worker("w2").Do(ctx, "POST", "/api/worker/heartbeat", protocol.HeartbeatRequest{}, &hb)
	if len(hb.Logins) != 0 {
		t.Fatalf("login delivered for an unassigned project: %+v", hb.Logins)
	}
	if err := e.worker("w2").StartLogin(ctx, l.LoginID); statusOf(err) != 403 {
		t.Fatalf("start for an unassigned project: %v", err)
	}
}

func TestLoginChangeFeed(t *testing.T) {
	e := newLoginEnv(t)
	ctx := context.Background()
	l := e.create(t, "w1", "acme", "")
	w1 := e.worker("w1")
	w1.StartLogin(ctx, l.LoginID)
	w1.SetLoginURL(ctx, l.LoginID, "https://claude.ai/oauth/authorize?s=1")
	e.admin.SendLoginCode(ctx, l.LoginID, loginTestCode)
	chs, err := e.s.store.Changes(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := e.s.changeMessages(chs)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range msgs {
		if m.kind == protocol.StreamRemoteLogin {
			found = true
			if !strings.Contains(string(m.data), `"url":"https://claude.ai/oauth/authorize?s=1"`) || strings.Contains(string(m.data), loginTestCode) {
				t.Fatalf("event %s", m.data)
			}
		}
	}
	if !found {
		t.Fatal("no remote_login event")
	}
	e.assertNoCode(t)
}

func (e *loginEnv) storedLoginCode(t *testing.T, id string) sql.NullString {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(e.cfg.DataDir, "drover.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var c sql.NullString
	if err := db.QueryRow(`SELECT code FROM remote_logins WHERE id=?`, id).Scan(&c); err != nil {
		t.Fatal(err)
	}
	return c
}

func (e *loginEnv) assertNoCode(t *testing.T) {
	t.Helper()
	if strings.Contains(e.logs.String(), loginTestCode) {
		t.Fatalf("code in server logs:\n%s", e.logs.String())
	}
	ls, err := e.admin.Logins(context.Background(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range ls {
		if strings.Contains(l.URL+l.Error+l.Warning, loginTestCode) {
			t.Fatalf("code in view %+v", l)
		}
	}
	data, _, _ := e.admin.GetRaw(context.Background(), "/api/logins", 1<<20)
	if strings.Contains(string(data), "code") && strings.Contains(string(data), loginTestCode) {
		t.Fatalf("code in list %s", data)
	}
}

func decodeBody(resp *http.Response, v any) error {
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(v)
}
