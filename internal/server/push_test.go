package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/push"
)

func writeP8(t *testing.T, dir string) string {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(k)
	path := filepath.Join(dir, "AuthKey_KEY1234567.p8")
	writeFile(t, path, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})))
	return path
}

// apnsReq is one request the fake APNs got.
type apnsReq struct {
	env, token string
	header     http.Header
	payload    map[string]any
	raw        []byte
}

type fakeAPNsServer struct {
	*httptest.Server
	mu    sync.Mutex
	reqs  []apnsReq
	reply func(r apnsReq, w http.ResponseWriter) // nil: 200
}

func (f *fakeAPNsServer) take() []apnsReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.reqs
	f.reqs = nil
	return out
}

type pushEnv struct {
	*adminStatusEnv
	apns    *fakeAPNsServer
	jobs    chan pushJob // finished jobs
	mu      sync.Mutex
	reports []errorReport
	waits   []time.Duration // backoff sleeps
}

const pushBundle = "com.example.app"

func newPushEnv(t *testing.T) *pushEnv {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "projects", "acme")
	writeFile(t, filepath.Join(dir, "project.yaml"), "id: acme\nname: Acme\ntracker: {type: none}\nhosts: [w1]\nrepos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]\n")
	writeFile(t, filepath.Join(dir, "workflow.yaml"), "steps:\n  - {id: gate, type: approval}\n")
	e := &pushEnv{adminStatusEnv: &adminStatusEnv{t: t, adminTok: strings.Repeat("a", 20), w1Tok: strings.Repeat("b", 20)},
		jobs: make(chan pushJob, 64)}
	t.Setenv("T_ADMIN", e.adminTok)
	t.Setenv("T_W1", e.w1Tok)
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_ADMIN", Workers: map[string]string{"w1": "osenv:T_W1"},
		Push: &PushConfig{APNs: &APNsConfig{Enabled: true, TeamID: "TEAM123456", KeyID: "KEY1234567",
			KeyFile: writeP8(t, root), BundleID: pushBundle}}}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.stopPush)
	e.s = s
	if _, ok := s.bundle("acme"); !ok {
		t.Fatalf("project acme not loaded: %v", s.projects["acme"].err)
	}

	f := &fakeAPNsServer{}
	f.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("APNs request over HTTP/%d", r.ProtoMajor)
		}
		parts := strings.Split(r.URL.Path, "/") // "", env, "3", "device", token
		raw, _ := io.ReadAll(r.Body)
		req := apnsReq{env: parts[1], token: parts[4], header: r.Header.Clone(), raw: raw}
		json.Unmarshal(raw, &req.payload)
		f.mu.Lock()
		f.reqs = append(f.reqs, req)
		reply := f.reply
		f.mu.Unlock()
		if reply != nil {
			reply(req, w)
		}
	}))
	f.EnableHTTP2 = true
	f.StartTLS()
	t.Cleanup(f.Close)
	e.apns = f

	a := s.push.sender.(*push.APNs)
	a.Client, a.ProductionURL, a.SandboxURL = f.Client(), f.URL+"/production", f.URL+"/sandbox"
	s.push.backoff = func(n int, _ time.Duration) time.Duration { return time.Duration(n) * time.Second }
	s.push.sleep = func(_ context.Context, d time.Duration) error {
		e.mu.Lock()
		e.waits = append(e.waits, d)
		e.mu.Unlock()
		return nil
	}
	s.push.done = func(j pushJob) { e.jobs <- j }
	s.onReport = func(r errorReport) {
		e.mu.Lock()
		e.reports = append(e.reports, r)
		e.mu.Unlock()
	}

	e.ts = httptest.NewServer(s.routes())
	t.Cleanup(e.ts.Close)
	return e
}

func (e *pushEnv) register(tok, env, bundle, kind, run string) {
	e.t.Helper()
	body := map[string]any{"token": tok, "platform": "ios", "environment": env, "bundle_id": bundle, "kind": kind, "run_id": run}
	if code := e.post(e.adminTok, "/api/devices", body, nil); code != 204 {
		e.t.Fatalf("register %s: %d", tok, code)
	}
}

// leased creates a run and leases it to w1.
func (e *pushEnv) leased(key string) *protocol.Run {
	e.t.Helper()
	run, err := e.s.store.CreateRun("acme", key, "Title "+key, "", "", protocol.StatusQueued, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	if l, err := e.s.store.Lease("w1", "", []string{"acme"}, time.Minute, time.Minute, nil); err != nil || l == nil || l.ID != run.ID {
		e.t.Fatalf("lease: %v %v", l, err)
	}
	return run
}

func (e *pushEnv) update(id string, u protocol.RunUpdate) {
	e.t.Helper()
	if code := e.post(e.w1Tok, "/api/worker/runs/"+id+"/update", u, nil); code != 204 {
		e.t.Fatalf("update %s %s: %d", id, u.Status, code)
	}
}

// next waits for the next finished alert job and returns what APNs got for
// it (Live Activity jobs and requests are skipped: see nextLA).
func (e *pushEnv) next() (pushJob, []apnsReq) {
	e.t.Helper()
	return e.nextOf("")
}

// nextLA is next for Live Activity jobs.
func (e *pushEnv) nextLA() (pushJob, []apnsReq) {
	e.t.Helper()
	return e.nextOf(protocol.DeviceKindLiveActivity)
}

func (e *pushEnv) nextOf(kind string) (pushJob, []apnsReq) {
	e.t.Helper()
	pushType := "alert"
	if kind != "" {
		pushType = kind
	}
	// One sender goroutine: the requests of a job are done when it is.
	var reqs []apnsReq
	for {
		select {
		case j := <-e.jobs:
			for _, r := range e.apns.take() {
				if r.header.Get("apns-push-type") == pushType {
					reqs = append(reqs, r)
				}
			}
			if j.kind == kind {
				return j, reqs
			}
		case <-time.After(10 * time.Second):
			e.t.Fatal("no push job finished")
			return pushJob{}, nil
		}
	}
}

func (e *pushEnv) tokens() map[string]bool {
	e.t.Helper()
	ds, err := e.s.store.ListDevices("")
	if err != nil {
		e.t.Fatal(err)
	}
	m := map[string]bool{}
	for _, d := range ds {
		m[d.Token] = true
	}
	return m
}

func waiting(step, kind string, visit int) protocol.RunUpdate {
	return protocol.RunUpdate{Status: protocol.StatusRunning, CurrentStep: step, WaitingFor: kind,
		State: json.RawMessage(`{"visits":{"` + step + `":` + strconv.Itoa(visit) + `}}`)}
}

func TestPushDispatch(t *testing.T) {
	e := newPushEnv(t)
	e.register("aa01", "sandbox", pushBundle, "device", "")
	e.register("bb02", "production", pushBundle, "device", "")
	e.register("cc03", "production", "com.other.app", "device", "")
	e.register("dd04", "production", pushBundle, "pushtostart", "")
	run := e.leased("A-1")
	e.register("ee05", "production", pushBundle, "liveactivity", run.ID)

	// Waiting for approval: one APPROVAL push per app device, each to its
	// environment.
	e.update(run.ID, waiting("gate", "approval", 1))
	j, reqs := e.next()
	if j.event != push.EventApproval || len(reqs) != 2 {
		t.Fatalf("approval: event %s, %d requests", j.event, len(reqs))
	}
	got := map[string]string{}
	for _, r := range reqs {
		got[r.token] = r.env
		aps := r.payload["aps"].(map[string]any)
		alert := aps["alert"].(map[string]any)
		if aps["category"] != "APPROVAL" || r.payload["event"] != "approval" || r.payload["run_id"] != run.ID ||
			r.payload["approval_key"] != "gate#1" || alert["title"] != "Acme · A-1" || alert["body"] != "Waiting for approval in gate" {
			t.Fatalf("approval payload: %s", r.raw)
		}
		if r.header.Get("apns-collapse-id") != run.ID || r.header.Get("apns-topic") != pushBundle ||
			r.header.Get("apns-push-type") != "alert" || r.header.Get("apns-priority") != "10" || r.header.Get("apns-expiration") == "" {
			t.Fatalf("headers: %v", r.header)
		}
	}
	if len(got) != 2 || got["aa01"] != "sandbox" || got["bb02"] != "production" {
		t.Fatalf("recipients: %v", got)
	}

	// The worker keeps reporting the same wait: no new push. The next job
	// (FIFO) is the input wait.
	e.update(run.ID, waiting("gate", "approval", 1))
	e.update(run.ID, protocol.RunUpdate{Status: protocol.StatusRunning, CurrentStep: "refine", WaitingFor: "input",
		State: json.RawMessage(`{"visits":{"refine":1},"ask":{"key":"ask#1"}}`)})
	j, reqs = e.next()
	if j.event != push.EventInput || len(reqs) != 2 || reqs[0].payload["approval_key"] != "ask#1" ||
		reqs[0].payload["aps"].(map[string]any)["category"] != push.CategoryInput ||
		reqs[0].payload["aps"].(map[string]any)["alert"].(map[string]any)["body"] != "Waiting for answers in refine" {
		t.Fatalf("input: event %s, %d requests, %s", j.event, len(reqs), reqs[0].raw)
	}

	// The push's approval_key is the Decision.Key: accepted once, then 409.
	dec := protocol.Decision{Key: reqs[0].payload["approval_key"].(string), Approved: true, Answers: []string{"x"}}
	if code := e.post(e.adminTok, "/api/runs/"+run.ID+"/decision", dec, nil); code != 204 {
		t.Fatalf("decision: %d", code)
	}
	if code := e.post(e.adminTok, "/api/runs/"+run.ID+"/decision", dec, nil); code != 409 {
		t.Fatalf("repeated decision: %d, want 409", code)
	}

	// Failed, with a long message: RUN_STATUS, truncated to fit.
	e.update(run.ID, protocol.RunUpdate{Status: protocol.StatusFailed, CurrentStep: "refine", ErrorStep: "build",
		Message: strings.Repeat("error ", 2000), FailureKind: protocol.FailureTask})
	j, reqs = e.next()
	if j.event != push.EventFailed || len(reqs) != 2 {
		t.Fatalf("failed: event %s, %d requests", j.event, len(reqs))
	}
	for _, r := range reqs {
		aps := r.payload["aps"].(map[string]any)
		body := aps["alert"].(map[string]any)["body"].(string)
		if len(r.raw) > push.MaxPayload || aps["category"] != "RUN_STATUS" || r.payload["approval_key"] != nil ||
			!strings.HasPrefix(body, "Failed in build: error") || !strings.HasSuffix(body, "…") {
			t.Fatalf("failed payload (%d bytes): %.300s", len(r.raw), r.raw)
		}
	}

	// Cancelled does not notify; the next job is the success of another run.
	r2 := e.leased("A-2")
	e.update(r2.ID, protocol.RunUpdate{Status: protocol.StatusCancelled})
	r3 := e.leased("A-3")
	e.update(r3.ID, protocol.RunUpdate{Status: protocol.StatusSucceeded, CurrentStep: "pr", PRURL: "https://github.com/o/r/pull/1"})
	j, reqs = e.next()
	if j.event != push.EventSucceeded || j.run.ID != r3.ID || len(reqs) != 2 {
		t.Fatalf("succeeded: event %s run %s, %d requests", j.event, j.run.ID, len(reqs))
	}
	body := reqs[0].payload["aps"].(map[string]any)["alert"].(map[string]any)["body"]
	if body != "Completed successfully\nhttps://github.com/o/r/pull/1" || reqs[0].payload["event"] != "succeeded" {
		t.Fatalf("succeeded payload: %s", reqs[0].raw)
	}
	for {
		select {
		case j := <-e.jobs:
			if j.kind == "" {
				t.Fatalf("unexpected push job %s for %s", j.event, j.run.ID)
			}
		default:
			return
		}
	}
}

// A run retried waits on the same key again: it left the wait in between,
// so it notifies again.
func TestPushApprovalAgainAfterLeavingWait(t *testing.T) {
	e := newPushEnv(t)
	e.register("aa01", "sandbox", pushBundle, "device", "")
	run := e.leased("A-1")
	e.update(run.ID, waiting("gate", "approval", 1))
	e.update(run.ID, protocol.RunUpdate{Status: protocol.StatusRunning, CurrentStep: "gate", State: json.RawMessage(`{"visits":{"gate":1}}`)})
	e.update(run.ID, waiting("gate", "approval", 1))
	for range 2 {
		if j, reqs := e.next(); j.event != push.EventApproval || len(reqs) != 1 {
			t.Fatalf("event %s, %d requests", j.event, len(reqs))
		}
	}
}

func TestPushErrorHandling(t *testing.T) {
	e := newPushEnv(t)
	e.register("a410", "sandbox", pushBundle, "device", "")
	e.register("b410", "sandbox", pushBundle, "device", "")
	e.register("c400", "sandbox", pushBundle, "device", "")
	e.register("d400", "sandbox", pushBundle, "device", "")
	e.register("e403", "sandbox", pushBundle, "device", "")
	e.register("f500", "sandbox", pushBundle, "device", "")
	e.register("a429", "production", pushBundle, "device", "")
	e.register("b413", "production", pushBundle, "device", "")
	e.register("c200", "production", pushBundle, "device", "")
	future := time.Now().Add(time.Hour).UnixMilli()
	past := time.Now().Add(-time.Hour).UnixMilli()
	var mu sync.Mutex
	calls := map[string]int{}
	e.apns.mu.Lock()
	e.apns.reply = func(r apnsReq, w http.ResponseWriter) {
		mu.Lock()
		calls[r.token]++
		n := calls[r.token]
		mu.Unlock()
		fail := func(code int, body string) {
			w.WriteHeader(code)
			io.WriteString(w, body)
		}
		switch r.token {
		case "a410": // rejected after it was registered: removed
			fail(410, `{"reason":"Unregistered","timestamp":`+itoa(future)+`}`)
		case "b410": // registered again after APNs saw it invalid: kept
			fail(410, `{"reason":"ExpiredToken","timestamp":`+itoa(past)+`}`)
		case "c400":
			fail(400, `{"reason":"BadDeviceToken"}`)
		case "d400":
			fail(400, `{"reason":"DeviceTokenNotForTopic"}`)
		case "e403":
			fail(403, `{"reason":"InvalidProviderToken"}`)
		case "f500":
			fail(500, `{"reason":"InternalServerError"}`)
		case "a429": // throttled twice, then delivered
			if n <= 2 {
				fail(429, `{"reason":"TooManyRequests"}`)
			}
		case "b413":
			fail(413, `{"reason":"PayloadTooLarge"}`)
		}
	}
	e.apns.mu.Unlock()

	run := e.leased("A-1")
	e.update(run.ID, protocol.RunUpdate{Status: protocol.StatusSucceeded})
	e.next()

	want := map[string]int{"a410": 1, "b410": 1, "c400": 1, "d400": 1, "e403": 1, "f500": 4, "a429": 3, "b413": 1, "c200": 1}
	mu.Lock()
	for tok, n := range want {
		if calls[tok] != n {
			t.Errorf("%s: %d requests, want %d", tok, calls[tok], n)
		}
	}
	mu.Unlock()
	toks := e.tokens()
	for tok, kept := range map[string]bool{"a410": false, "b410": true, "c400": false, "d400": false, "e403": true, "f500": true, "a429": true, "c200": true} {
		if toks[tok] != kept {
			t.Errorf("%s kept = %v, want %v", tok, toks[tok], kept)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	// Backoff: 1,2,3 for f500 and 1,2 for a429.
	if len(e.waits) != 5 {
		t.Errorf("backoff sleeps: %v", e.waits)
	}
	var msgs []string
	for _, r := range e.reports {
		if r.Kind != reportProcess || r.Op != "apns" {
			t.Errorf("report %+v", r)
		}
		msgs = append(msgs, r.Message)
	}
	all := strings.Join(msgs, "\n")
	for _, w := range []string{"403 InvalidProviderToken", "after 4 attempts: 500 InternalServerError", "413 PayloadTooLarge"} {
		if !strings.Contains(all, w) {
			t.Errorf("reports missing %q:\n%s", w, all)
		}
	}
	if len(msgs) != 3 || strings.Contains(all, "e403") || strings.Contains(all, "bearer") {
		t.Errorf("reports:\n%s", all)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// The handler answers 204 while APNs hangs, and the queue drops instead of
// blocking when full.
func TestPushDoesNotBlockHandler(t *testing.T) {
	e := newPushEnv(t)
	e.register("aa01", "sandbox", pushBundle, "device", "")
	release := make(chan struct{})
	e.apns.mu.Lock()
	e.apns.reply = func(apnsReq, http.ResponseWriter) { <-release }
	e.apns.mu.Unlock()

	run := e.leased("A-1")
	start := time.Now()
	e.update(run.ID, waiting("gate", "approval", 1))
	// Each new visit is a new wait; well beyond the queue size.
	for i := 0; i < pushQueueSize+10; i++ {
		e.update(run.ID, protocol.RunUpdate{Status: protocol.StatusRunning, CurrentStep: "gate", WaitingFor: "approval",
			State: json.RawMessage(`{"visits":{"gate":` + itoa(int64(i+2)) + `}}`)})
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("updates took %s with APNs blocked", d)
	}

	// APNs down: still 204.
	close(release)
	e.apns.Close()
	r2 := e.leased("A-2")
	e.update(r2.ID, protocol.RunUpdate{Status: protocol.StatusFailed, Message: "x"})
}

func TestPushConfig(t *testing.T) {
	dir := t.TempDir()
	key := writeP8(t, dir)
	t.Setenv("T_ADMIN", strings.Repeat("a", 20))
	base := func(p *PushConfig) *Config {
		return &Config{DataDir: filepath.Join(dir, "data"), ProjectsDir: filepath.Join(dir, "projects"), AdminToken: "osenv:T_ADMIN", Push: p}
	}
	full := func() *APNsConfig {
		return &APNsConfig{Enabled: true, TeamID: "T", KeyID: "K", KeyFile: key, BundleID: pushBundle}
	}
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))

	for name, p := range map[string]*PushConfig{
		"absent": nil, "no apns": {}, "disabled": {APNs: &APNsConfig{Enabled: false}},
	} {
		s, err := New(base(p), discard)
		if err != nil || s.push != nil {
			t.Fatalf("%s: push=%v err=%v", name, s != nil && s.push != nil, err)
		}
		s.store.Close()
	}

	writeFile(t, filepath.Join(dir, "bad.p8"), "-----BEGIN PRIVATE KEY-----\nnope\n-----END PRIVATE KEY-----\n")
	for name, tc := range map[string]struct {
		mod  func(*APNsConfig)
		want string
	}{
		"team_id":   {func(c *APNsConfig) { c.TeamID = "" }, "push.apns: team_id required when enabled"},
		"several":   {func(c *APNsConfig) { c.KeyID, c.BundleID = "", "" }, "push.apns: key_id, bundle_id required"},
		"key_file":  {func(c *APNsConfig) { c.KeyFile = "" }, "key_file required"},
		"missing":   {func(c *APNsConfig) { c.KeyFile = filepath.Join(dir, "nope.p8") }, "push.apns.key_file"},
		"not a key": {func(c *APNsConfig) { c.KeyFile = filepath.Join(dir, "bad.p8") }, "not a PEM ECDSA private key"},
	} {
		c := full()
		tc.mod(c)
		if _, err := New(base(&PushConfig{APNs: c}), discard); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}

	// server.yaml: key_file relative to the file.
	yml := filepath.Join(dir, "server.yaml")
	writeFile(t, yml, "admin_token: osenv:T_ADMIN\npush:\n  apns:\n    enabled: true\n    team_id: T\n    key_id: K\n    key_file: AuthKey_KEY1234567.p8\n    bundle_id: com.example.app\n")
	c, err := LoadConfig(yml)
	if err != nil {
		t.Fatal(err)
	}
	if c.Push.APNs.KeyFile != key {
		t.Fatalf("key_file = %s, want %s", c.Push.APNs.KeyFile, key)
	}
	s, err := New(c, discard)
	if err != nil || s.push == nil {
		t.Fatalf("from yaml: %v", err)
	}
	s.stopPush()
	s.store.Close()
}
