package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/textutil"
	"github.com/joaovescudero/drover/internal/worker"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

type pairEnv struct {
	root  string
	cfg   *Config
	logs  *syncBuffer
	s     *Server
	ts    *httptest.Server
	admin *client.Client
	done  bool
}

func writePairProject(t *testing.T, root, id, hosts string) {
	t.Helper()
	dir := filepath.Join(root, "projects", id)
	writeFile(t, filepath.Join(dir, "project.yaml"), "id: "+id+"\n"+hosts+"tracker: {type: none}\nrepos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]\n")
	writeFile(t, filepath.Join(dir, "workflow.yaml"), "steps:\n  - {id: gate, type: approval}\n")
}

func newPairEnv(t *testing.T) *pairEnv {
	t.Helper()
	root := t.TempDir()
	writePairProject(t, root, "acme", "hosts: [w1]\n")
	writePairProject(t, root, "open", "")
	writePairProject(t, root, "other", "hosts: [w1]\n")
	adminTok := strings.Repeat("a", 20)
	t.Setenv("T_PAIR_ADMIN", adminTok)
	t.Setenv("T_PAIR_W1", strings.Repeat("b", 20))
	e := &pairEnv{root: root, logs: &syncBuffer{}, cfg: &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_PAIR_ADMIN", Workers: map[string]string{"w1": "osenv:T_PAIR_W1"}}}
	e.start(t)
	return e
}

func (e *pairEnv) start(t *testing.T) {
	t.Helper()
	s, err := New(e.cfg, slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		t.Fatal(err)
	}
	e.s, e.ts, e.done = s, httptest.NewServer(s.routes()), false
	e.admin = client.New(e.ts.URL, strings.Repeat("a", 20))
	t.Cleanup(e.stop)
}

func (e *pairEnv) stop() {
	if e.done {
		return
	}
	e.done = true
	e.ts.CloseClientConnections()
	e.ts.Close()
	e.s.stopStreams()
	e.s.store.Close()
}

func statusCode(err error) int {
	var se *client.StatusError
	if errors.As(err, &se) {
		return se.Code
	}
	return 0
}

func (e *pairEnv) pair(t *testing.T, req protocol.PairingRequest) protocol.PairingResponse {
	t.Helper()
	res, err := e.admin.CreatePairing(context.Background(), req)
	if err != nil {
		t.Fatalf("create pairing %+v: %v", req, err)
	}
	return res
}

func (e *pairEnv) workers(t *testing.T) map[string]protocol.Worker {
	t.Helper()
	var ws []protocol.Worker
	if _, err := e.admin.Do(context.Background(), "GET", "/api/workers", nil, &ws); err != nil {
		t.Fatal(err)
	}
	out := map[string]protocol.Worker{}
	for _, w := range ws {
		out[w.ID] = w
	}
	return out
}

var displayCodeRe = regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{4}-[0-9A-HJKMNP-TV-Z]{4}$`)

func TestPairWorkerE2E(t *testing.T) {
	e := newPairEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	model := "opus"
	if _, err := e.admin.Do(ctx, "PUT", "/api/projects/acme/settings", protocol.ProjectSettings{AI: &config.AISettings{Model: &model}}, nil); err != nil {
		t.Fatal(err)
	}
	stream := (&streamEnv{s: e.s, ts: e.ts, admin: strings.Repeat("a", 20)}).open(t, "", "")
	stream.until(t, func(m sseMsg) bool { return m.event == protocol.StreamHello })

	res := e.pair(t, protocol.PairingRequest{WorkerID: "new-host", Projects: []string{"open", "acme", "acme"}})
	if !displayCodeRe.MatchString(res.Code) || res.ID == "" || strings.Join(res.Projects, ",") != "acme,open" {
		t.Fatalf("pairing %+v", res)
	}
	if d := time.Until(res.ExpiresAt); d < 9*time.Minute || d > 11*time.Minute {
		t.Fatalf("default ttl: expires in %s", d)
	}
	raw, _, err := e.admin.GetRaw(ctx, "/api/workers/pairings", 1<<20)
	if err != nil || bytes.Contains(raw, []byte(res.Code)) || bytes.Contains(raw, []byte(`"code"`)) {
		t.Fatalf("pairings list leaks the code or failed: %s %v", raw, err)
	}
	var pending []protocol.PairingInfo
	json.Unmarshal(raw, &pending)
	if len(pending) != 1 || pending[0].ID != res.ID || pending[0].WorkerID != "new-host" {
		t.Fatalf("pending %s", raw)
	}

	for name, c := range map[string]struct {
		req  protocol.PairingRequest
		code int
	}{
		"pending":    {protocol.PairingRequest{WorkerID: "new-host"}, 409},
		"config":     {protocol.PairingRequest{WorkerID: "w1"}, 409},
		"reserved":   {protocol.PairingRequest{WorkerID: "pairings"}, 400},
		"invalid":    {protocol.PairingRequest{WorkerID: "Bad Id"}, 400},
		"ttl long":   {protocol.PairingRequest{WorkerID: "x1", TTL: "2h"}, 400},
		"ttl short":  {protocol.PairingRequest{WorkerID: "x1", TTL: "30s"}, 400},
		"ttl bad":    {protocol.PairingRequest{WorkerID: "x1", TTL: "soon"}, 400},
		"no project": {protocol.PairingRequest{WorkerID: "x1", Projects: []string{"ghost"}}, 400},
	} {
		if _, err := e.admin.CreatePairing(ctx, c.req); statusCode(err) != c.code {
			t.Errorf("%s: %v, want %d", name, err, c.code)
		}
	}

	m := stream.until(t, func(m sseMsg) bool { return m.event == protocol.StreamPairing })
	var pi protocol.PairingInfo
	json.Unmarshal([]byte(m.data), &pi)
	if pi.ID != res.ID || pi.Status != protocol.PairingPending {
		t.Fatalf("created event %s", m.data)
	}

	typed := strings.ToLower(strings.ReplaceAll(res.Code, "-", " "))
	red, err := client.Pair(ctx, e.ts.URL, protocol.PairRedeemRequest{Code: typed, Hostname: "box", OS: "linux", Arch: "arm64"})
	if err != nil || red.WorkerID != "new-host" || len(red.Token) != 48 || strings.Join(red.Projects, ",") != "acme,open" {
		t.Fatalf("redeem %+v %v", red, err)
	}
	_, err = client.Pair(ctx, e.ts.URL, protocol.PairRedeemRequest{Code: res.Code})
	if statusCode(err) != 400 || !strings.Contains(err.Error(), pairInvalidMsg) {
		t.Fatalf("second redeem: %v", err)
	}
	used := stream.until(t, func(m sseMsg) bool { return m.event == protocol.StreamPairing })
	if !strings.Contains(used.data, `"status":"used"`) || !strings.Contains(used.data, `"used_at"`) {
		t.Fatalf("used event %s", used.data)
	}
	stream.until(t, func(m sseMsg) bool {
		return m.event == protocol.StreamWorker && strings.Contains(m.data, `"id":"new-host"`)
	})

	acme, _ := e.s.store.ProjectSettings("acme")
	if acme.Hosts == nil || strings.Join(*acme.Hosts, ",") != "new-host,w1" || acme.AI == nil || acme.AI.Model == nil || *acme.AI.Model != "opus" {
		t.Fatalf("acme settings %+v", acme)
	}
	if open, _ := e.s.store.ProjectSettings("open"); !open.Empty() {
		t.Fatalf("open project got an override: %+v", open)
	}
	if b, ok := e.s.bundle("acme"); !ok || !b.Project.AllowsHost("new-host") {
		t.Fatal("acme not reloaded with the paired host")
	}

	tokFile := filepath.Join(e.root, "wk", "worker.token")
	writeFile(t, tokFile, red.Token+"\n")
	wk, err := worker.New(&worker.Config{Server: e.ts.URL, Token: "file:" + tokFile, Name: "new-host", Projects: []string{"acme"},
		DataDir: filepath.Join(e.root, "wk"), Capacity: 2, HeartbeatInterval: 50 * time.Millisecond}, e.s.log)
	if err != nil {
		t.Fatal(err)
	}
	wctx, wcancel := context.WithCancel(ctx)
	wdone := make(chan struct{})
	go func() { wk.Run(wctx); close(wdone) }()
	waitFor(t, 10*time.Second, "paired worker heartbeat", func() bool {
		w := e.workers(t)["new-host"]
		return w.Online && w.Source == protocol.WorkerSourcePaired
	})
	if w := e.workers(t)["w1"]; w.Source != "" {
		t.Fatalf("config worker source %q", w.Source)
	}
	wapi := client.New(e.ts.URL, red.Token)
	if _, err := wapi.Do(ctx, "GET", "/api/worker/bundle/acme", nil, nil); err != nil {
		t.Fatalf("bundle acme: %v", err)
	}
	if _, err := wapi.Do(ctx, "GET", "/api/worker/bundle/other", nil, nil); statusCode(err) != 403 {
		t.Fatalf("bundle other: %v", err)
	}
	if _, err := client.New(e.ts.URL, strings.Repeat("b", 20)).Do(ctx, "GET", "/api/worker/bundle/acme", nil, nil); err != nil {
		t.Fatalf("server.yaml token: %v", err)
	}
	one := 1
	if _, err := e.admin.Do(ctx, "PUT", "/api/workers/new-host/settings", protocol.WorkerSettings{Capacity: &one}, nil); err != nil {
		t.Fatalf("paired worker settings: %v", err)
	}
	if _, err := e.admin.Do(ctx, "POST", "/api/workers/new-host/update", nil, nil); statusCode(err) == 404 {
		t.Fatalf("force update of paired worker: %v", err)
	}
	wcancel()
	<-wdone

	e.stop()
	e.start(t)
	if b, ok := e.s.bundle("acme"); !ok || !b.Project.AllowsHost("new-host") {
		t.Fatalf("after restart acme: %v", e.s.projects["acme"].err)
	}
	wapi = client.New(e.ts.URL, red.Token)
	if _, err := wapi.Do(ctx, "GET", "/api/worker/bundle/acme", nil, nil); err != nil {
		t.Fatalf("paired token after restart: %v", err)
	}
	if w := e.workers(t)["new-host"]; w.Source != protocol.WorkerSourcePaired || w.Revoked {
		t.Fatalf("after restart: %+v", w)
	}

	stream = (&streamEnv{s: e.s, ts: e.ts, admin: strings.Repeat("a", 20)}).open(t, "", "")
	stream.until(t, func(m sseMsg) bool { return m.event == protocol.StreamHello })
	if err := e.admin.RevokeWorkerToken(ctx, "w1"); statusCode(err) != 409 {
		t.Fatalf("revoke config worker: %v", err)
	}
	if err := e.admin.RevokeWorkerToken(ctx, "ghost"); statusCode(err) != 404 {
		t.Fatalf("revoke unknown: %v", err)
	}
	if err := e.admin.RevokeWorkerToken(ctx, "new-host"); err != nil {
		t.Fatal(err)
	}
	if _, err := wapi.Do(ctx, "GET", "/api/worker/bundle/acme", nil, nil); statusCode(err) != 401 {
		t.Fatalf("revoked token: %v", err)
	}
	rv := stream.until(t, func(m sseMsg) bool { return m.event == protocol.StreamWorker })
	if !strings.Contains(rv.data, `"id":"new-host"`) || !strings.Contains(rv.data, `"revoked":true`) {
		t.Fatalf("revoke event %s", rv.data)
	}
	if w := e.workers(t)["new-host"]; !w.Revoked || w.Source != protocol.WorkerSourcePaired {
		t.Fatalf("revoked listing %+v", w)
	}
	if !e.s.knownWorker("new-host") {
		t.Fatal("revoked id must stay known")
	}

	c2 := e.pair(t, protocol.PairingRequest{WorkerID: "spare", TTL: "5m"})
	if err := e.admin.CancelPairing(ctx, c2.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.admin.CancelPairing(ctx, c2.ID); statusCode(err) != 404 {
		t.Fatalf("cancel twice: %v", err)
	}
	stream.until(t, func(m sseMsg) bool {
		return m.event == protocol.StreamPairing && strings.Contains(m.data, c2.ID) && strings.Contains(m.data, `"status":"cancelled"`)
	})
	c3 := e.pair(t, protocol.PairingRequest{WorkerID: "late", TTL: "1m"})
	advanceClock(e.s, 2*time.Minute)
	e.s.gcPairings(e.s.opts.now())
	stream.until(t, func(m sseMsg) bool {
		return m.event == protocol.StreamPairing && strings.Contains(m.data, c3.ID) && strings.Contains(m.data, `"status":"expired"`)
	})
	if ps, err := e.admin.Pairings(ctx); err != nil || len(ps) != 0 {
		t.Fatalf("pending after cancel/expire: %+v %v", ps, err)
	}
	if _, err := client.Pair(ctx, e.ts.URL, protocol.PairRedeemRequest{Code: c3.Code}); statusCode(err) != 400 {
		t.Fatalf("expired code: %v", err)
	}

	r2 := e.pair(t, protocol.PairingRequest{WorkerID: "new-host", Projects: []string{"acme"}})
	red2, err := client.Pair(ctx, e.ts.URL, protocol.PairRedeemRequest{Code: r2.Code})
	if err != nil || red2.WorkerID != "new-host" {
		t.Fatalf("re-pair revoked id: %+v %v", red2, err)
	}
	if _, err := client.New(e.ts.URL, red2.Token).Do(ctx, "GET", "/api/worker/bundle/acme", nil, nil); err != nil {
		t.Fatalf("re-paired token: %v", err)
	}
	if acme, _ := e.s.store.ProjectSettings("acme"); strings.Join(*acme.Hosts, ",") != "new-host,w1" {
		t.Fatalf("re-pair duplicated hosts: %v", *acme.Hosts)
	}

	stream.close()
	secrets := []string{red.Token, red2.Token}
	for _, c := range []string{res.Code, c2.Code, c3.Code, r2.Code} {
		secrets = append(secrets, c, normalizeCode(c))
	}
	var events strings.Builder
	for len(stream.msgs) > 0 {
		events.WriteString((<-stream.msgs).data)
	}
	e.stop()
	var db []byte
	for _, suffix := range []string{"", "-wal"} {
		b, _ := os.ReadFile(filepath.Join(e.cfg.DataDir, "drover.db"+suffix))
		db = append(db, b...)
	}
	logs := e.logs.String()
	if !strings.Contains(logs, "worker paired") {
		t.Fatalf("logs miss the pairing:\n%s", logs)
	}
	for _, sec := range secrets {
		if strings.Contains(logs, sec) || strings.Contains(events.String(), sec) || bytes.Contains(db, []byte(sec)) {
			t.Errorf("secret %q leaked (logs %v, events %v, db %v)", sec, strings.Contains(logs, sec), strings.Contains(events.String(), sec), bytes.Contains(db, []byte(sec)))
		}
	}
}

func TestPairAttemptsAndRateLimit(t *testing.T) {
	e := newPairEnv(t)
	ctx := context.Background()
	res := e.pair(t, protocol.PairingRequest{WorkerID: "nh"})
	for range 5 {
		if _, err := client.Pair(ctx, e.ts.URL, protocol.PairRedeemRequest{Code: "0000-0000"}); statusCode(err) != 400 {
			t.Fatalf("wrong code: %v", err)
		}
	}
	_, err := client.Pair(ctx, e.ts.URL, protocol.PairRedeemRequest{Code: res.Code})
	if statusCode(err) != 400 || !strings.Contains(err.Error(), pairInvalidMsg) {
		t.Fatalf("right code after 5 errors: %v", err)
	}
	for range 3 {
		req, _ := http.NewRequest("POST", e.ts.URL+"/api/pair", strings.NewReader("{bad"))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 400 || !strings.Contains(string(b), pairInvalidMsg) {
			t.Fatalf("bad body: %d %s", resp.StatusCode, b)
		}
	}
	req, _ := http.NewRequest("POST", e.ts.URL+"/api/pair", strings.NewReader(`{"code":"x"}`))
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Fatalf("10th request: %d", resp.StatusCode)
	}
	req, _ = http.NewRequest("POST", e.ts.URL+"/api/pair", strings.NewReader(`{"code":"x"}`))
	req.Header.Set("X-Forwarded-For", "198.51.100.7")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("11th request: %d retry-after=%q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	advanceClock(e.s, pairRateWindow+time.Second)
	e.s.gcPairings(e.s.opts.now())
	if n := len(e.s.pairLimit.hits); n != 0 {
		t.Fatalf("limiter entries after gc: %d", n)
	}
	if _, err := client.Pair(ctx, e.ts.URL, protocol.PairRedeemRequest{Code: "x"}); statusCode(err) != 400 {
		t.Fatalf("after window: %v", err)
	}
}

func TestPairConfigWorkerWins(t *testing.T) {
	e := newPairEnv(t)
	ctx := context.Background()
	res := e.pair(t, protocol.PairingRequest{WorkerID: "dup"})
	red, err := client.Pair(ctx, e.ts.URL, protocol.PairRedeemRequest{Code: res.Code})
	if err != nil {
		t.Fatal(err)
	}
	e.stop()
	t.Setenv("T_PAIR_DUP", strings.Repeat("d", 20))
	e.cfg.Workers["dup"] = "osenv:T_PAIR_DUP"
	e.logs = &syncBuffer{}
	e.start(t)
	if !strings.Contains(e.logs.String(), "server.yaml wins") {
		t.Fatalf("no boot warning:\n%s", e.logs.String())
	}
	if _, err := client.New(e.ts.URL, red.Token).Do(ctx, "GET", "/api/worker/bundle/open", nil, nil); statusCode(err) != 401 {
		t.Fatalf("paired token of a server.yaml id: %v", err)
	}
	if _, err := client.New(e.ts.URL, strings.Repeat("d", 20)).Do(ctx, "GET", "/api/worker/bundle/open", nil, nil); err != nil {
		t.Fatalf("server.yaml token: %v", err)
	}
	if w := e.workers(t)["dup"]; w.Source != "" {
		t.Fatalf("config wins in the listing: %+v", w)
	}
}

func TestPairingCodeFormat(t *testing.T) {
	seen := map[string]bool{}
	for range 200 {
		c, err := newPairingCode()
		if err != nil || len(c) != pairCodeLen || seen[c] {
			t.Fatalf("code %q %v", c, err)
		}
		seen[c] = true
		for _, r := range c {
			if !strings.ContainsRune(textutil.Crockford, r) {
				t.Fatalf("code %q has %q", c, r)
			}
		}
		if normalizeCode(strings.ToLower(textutil.GroupCode(c))) != c {
			t.Fatalf("normalize %q", c)
		}
	}
	if got := normalizeCode(" ol1i-OOzz "); got != "011100ZZ" {
		t.Fatalf("normalize: %q", got)
	}
	if !slices.Contains(reservedWorkerIDs, "update") {
		t.Fatal("update must be reserved")
	}
}
