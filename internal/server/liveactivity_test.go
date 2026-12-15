package server

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/push"
	"github.com/joaovescudero/drover/internal/store"
)

// laBody is the decoded aps of a liveactivity push.
type laBody struct {
	Timestamp     float64        `json:"timestamp"`
	Event         string         `json:"event"`
	ContentState  map[string]any `json:"content-state"`
	DismissalDate float64        `json:"dismissal-date"`
}

func laAPS(t *testing.T, r apnsReq) laBody {
	t.Helper()
	aps, ok := r.payload["aps"].(map[string]any)
	if !ok {
		t.Fatalf("no aps: %s", r.raw)
	}
	b := laBody{Event: aps["event"].(string), ContentState: aps["content-state"].(map[string]any)}
	b.Timestamp, _ = aps["timestamp"].(float64)
	b.DismissalDate, _ = aps["dismissal-date"].(float64)
	return b
}

func (e *pushEnv) registerLA(tok, bundle, run, previous string) int {
	e.t.Helper()
	body := map[string]any{"token": tok, "platform": "ios", "environment": "sandbox", "bundle_id": bundle,
		"kind": "liveactivity", "run_id": run, "previous_token": previous}
	return e.post(e.adminTok, "/api/devices", body, nil)
}

// expectNoLA fails if a Live Activity job finishes within a short wait.
func (e *pushEnv) expectNoLA() {
	e.t.Helper()
	deadline := time.After(300 * time.Millisecond)
	for {
		select {
		case j := <-e.jobs:
			if j.kind == protocol.DeviceKindLiveActivity {
				e.t.Fatalf("unexpected live activity %s for %s (%s/%s)", j.event, j.run.ID, j.run.Status, j.run.CurrentStep)
			}
		case <-deadline:
			e.apns.take()
			return
		}
	}
}

func checkHeaders(t *testing.T, r apnsReq, prio string, ttl time.Duration) {
	t.Helper()
	h := r.header
	if h.Get("apns-push-type") != "liveactivity" || h.Get("apns-topic") != pushBundle+".push-type.liveactivity" ||
		h.Get("apns-priority") != prio {
		t.Fatalf("headers: %v", h)
	}
	sec := h.Get("apns-expiration")
	n, err := strconv.ParseInt(sec, 10, 64)
	if err != nil {
		t.Fatalf("apns-expiration %q", sec)
	}
	if d := time.Until(time.Unix(n, 0)); d < ttl-time.Minute || d > ttl+time.Minute {
		t.Fatalf("apns-expiration %s is %s from now, want ~%s", sec, d, ttl)
	}
}

// settleLA waits until the Live Activity watcher handled every change
// written so far (its pushes are queued).
func (e *pushEnv) settleLA() {
	e.t.Helper()
	_, max, err := e.s.store.ChangeBounds()
	if err != nil {
		e.t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for e.s.push.la.cursor.Load() < max {
		if time.Now().After(deadline) {
			e.t.Fatal("live activity watcher stuck")
		}
		time.Sleep(time.Millisecond)
	}
}

// laDevice stores a Live Activity token created at `at`.
func (e *pushEnv) laDevice(tok, run string, at time.Time) {
	e.t.Helper()
	d := store.Device{Token: tok, Platform: "ios", Environment: "sandbox", BundleID: pushBundle,
		Kind: protocol.DeviceKindLiveActivity, RunID: run}
	if err := e.s.store.UpsertDevice(d, at); err != nil {
		e.t.Fatal(err)
	}
}

func TestLiveActivityDispatch(t *testing.T) {
	e := newPushEnv(t)
	run := e.leased("A-1")
	other := e.leased("A-2")
	e.settleLA()
	e.register("dd04", "sandbox", pushBundle, "pushtostart", "")
	if code := e.registerLA("cc03", "com.other.app", run.ID, ""); code != 204 {
		t.Fatal(code)
	}
	if code := e.registerLA("bb02", pushBundle, other.ID, ""); code != 204 {
		t.Fatal(code)
	}
	j, _ := e.nextLA() // the registration of bb02 sends the current state
	if j.run.ID != other.ID || j.to == nil || j.to.Token != "bb02" {
		t.Fatalf("registration push: %+v", j)
	}

	// Registering sends the current state to the new token only.
	if code := e.registerLA("aa01", pushBundle, run.ID, ""); code != 204 {
		t.Fatal(code)
	}
	j, reqs := e.nextLA()
	if j.event != push.LAEventUpdate || len(reqs) != 1 || reqs[0].token != "aa01" {
		t.Fatalf("registration: %s, %d requests", j.event, len(reqs))
	}
	checkHeaders(t, reqs[0], "5", time.Hour)

	// A step change: one update, priority 5, to the run's token only.
	e.update(run.ID, protocol.RunUpdate{Status: protocol.StatusRunning, CurrentStep: "implement", Message: "codando"})
	j, reqs = e.nextLA()
	if j.event != push.LAEventUpdate || len(reqs) != 1 || reqs[0].token != "aa01" || reqs[0].env != "sandbox" {
		t.Fatalf("step: %s, %d requests", j.event, len(reqs))
	}
	checkHeaders(t, reqs[0], "5", time.Hour)
	b := laAPS(t, reqs[0])
	cs := b.ContentState
	if cs["step"] != "implement" || cs["status"] != "running" || cs["waiting_for"] != "" || cs["message"] != "codando" ||
		cs["started_at"] != float64(run.CreatedAt.Unix()) || b.DismissalDate != 0 {
		t.Fatalf("content-state: %s", reqs[0].raw)
	}
	if now := float64(time.Now().Unix()); b.Timestamp < now-60 || b.Timestamp > now+1 {
		t.Fatalf("timestamp %v", b.Timestamp)
	}

	// The same state again (another message): no push.
	e.update(run.ID, protocol.RunUpdate{Status: protocol.StatusRunning, CurrentStep: "implement", Message: "ainda codando"})
	e.expectNoLA()

	// Waiting for approval: priority 10.
	e.update(run.ID, waiting("gate", "approval", 1))
	j, reqs = e.nextLA()
	if len(reqs) != 1 || laAPS(t, reqs[0]).ContentState["waiting_for"] != "approval" {
		t.Fatalf("approval: %d requests", len(reqs))
	}
	checkHeaders(t, reqs[0], "10", time.Hour)

	// Lease expiry (no handler involved): update with status queued. The
	// worker's lease is renewed by updates; take it again with a short one.
	if n, err := e.s.store.RequeueExpired(); err != nil || n != 0 {
		t.Fatalf("requeue before expiry: %d %v", n, err)
	}
	if err := e.s.store.RenewLeases("w1", []string{run.ID}, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if n, err := e.s.store.RequeueExpired(); err != nil || n != 1 {
		t.Fatalf("requeue: %d %v", n, err)
	}
	j, reqs = e.nextLA()
	if j.event != push.LAEventUpdate || len(reqs) != 1 || laAPS(t, reqs[0]).ContentState["status"] != "queued" {
		t.Fatalf("requeue: %s %d", j.event, len(reqs))
	}

	// Cancel: end, priority 10, dismissal in 30 min, 8 h expiration.
	if code := e.post(e.adminTok, "/api/runs/"+run.ID+"/cancel", nil, nil); code != 204 && code != 200 {
		t.Fatalf("cancel: %d", code)
	}
	j, reqs = e.nextLA()
	if j.event != push.LAEventEnd || len(reqs) != 1 {
		t.Fatalf("cancel: %s %d", j.event, len(reqs))
	}
	checkHeaders(t, reqs[0], "10", 8*time.Hour)
	b = laAPS(t, reqs[0])
	if b.Event != "end" || b.ContentState["status"] != "cancelled" {
		t.Fatalf("end: %s", reqs[0].raw)
	}
	if d := time.Until(time.Unix(int64(b.DismissalDate), 0)); d < 29*time.Minute || d > 31*time.Minute {
		t.Fatalf("dismissal-date in %s", d)
	}
	e.expectNoLA()

	// A run finished: registering is refused (409), nothing sent.
	if code := e.registerLA("ee05", pushBundle, run.ID, ""); code != 409 {
		t.Fatalf("finished run: %d", code)
	}
	e.expectNoLA()
}

func TestLiveActivityTokenGone(t *testing.T) {
	e := newPushEnv(t)
	e.apns.mu.Lock()
	e.apns.reply = func(r apnsReq, w http.ResponseWriter) {
		w.WriteHeader(410)
		w.Write([]byte(`{"reason":"Unregistered","timestamp":` + itoa(time.Now().Add(time.Hour).UnixMilli()) + `}`))
	}
	e.apns.mu.Unlock()
	run := e.leased("A-1")
	e.settleLA()
	if code := e.registerLA("aa01", pushBundle, run.ID, ""); code != 204 {
		t.Fatal(code)
	}
	if _, reqs := e.nextLA(); len(reqs) != 1 {
		t.Fatalf("%d requests", len(reqs))
	}
	if e.tokens()["aa01"] {
		t.Fatal("token kept after 410")
	}
}

func TestLiveActivityPreviousToken(t *testing.T) {
	e := newPushEnv(t)
	run := e.leased("A-1")
	e.settleLA()
	old := time.Now().Add(-3 * time.Hour).Truncate(time.Millisecond)
	e.laDevice("aa01", run.ID, old)
	if code := e.registerLA("bb02", pushBundle, run.ID, "AA01"); code != 204 {
		t.Fatal(code)
	}
	if _, reqs := e.nextLA(); len(reqs) != 1 || reqs[0].token != "bb02" {
		t.Fatalf("after replace: %v", reqs)
	}
	ds, _ := e.s.store.ListDevices(protocol.DeviceKindLiveActivity)
	if len(ds) != 1 || ds[0].Token != "bb02" || !ds[0].CreatedAt.Equal(old) {
		t.Fatalf("tokens: %+v", ds)
	}
}

func TestLiveActivityExpiry(t *testing.T) {
	e := newPushEnv(t)
	run := e.leased("A-1")
	e.update(run.ID, protocol.RunUpdate{Status: protocol.StatusRunning, CurrentStep: "implement"})
	e.settleLA()
	now := time.Now()
	old := now.Add(-laMaxAge - time.Minute)
	e.laDevice("aa01", run.ID, old)
	e.laDevice("bb02", run.ID, now.Add(-laMaxAge+time.Minute))
	pts := store.Device{Token: "cc03", Platform: "ios", Environment: "sandbox", BundleID: pushBundle, Kind: protocol.DeviceKindPushToStart}
	if err := e.s.store.UpsertDevice(pts, old); err != nil {
		t.Fatal(err)
	}
	e.s.expireLiveActivities(now)
	j, reqs := e.nextLA()
	if j.event != push.LAEventEnd || len(reqs) != 1 || reqs[0].token != "aa01" {
		t.Fatalf("expiry: %s %v", j.event, reqs)
	}
	b := laAPS(t, reqs[0])
	if b.ContentState["status"] != "running" || b.ContentState["step"] != "implement" || int64(b.DismissalDate) != now.Unix() {
		t.Fatalf("expiry payload: %s", reqs[0].raw)
	}
	checkHeaders(t, reqs[0], "10", 8*time.Hour)
	toks := e.tokens()
	if toks["aa01"] || !toks["bb02"] || !toks["cc03"] {
		t.Fatalf("tokens: %v", toks)
	}
	// At most once a minute: bb02 crosses the limit 1 min later.
	e.s.expireLiveActivities(now.Add(90 * time.Second).Add(-time.Minute))
	e.expectNoLA()
	if !e.tokens()["bb02"] {
		t.Fatal("bb02 removed before a minute")
	}
	e.s.expireLiveActivities(now.Add(90 * time.Second))
	if j, reqs := e.nextLA(); j.event != push.LAEventEnd || len(reqs) != 1 || reqs[0].token != "bb02" {
		t.Fatalf("bb02 expiry: %s %v", j.event, reqs)
	}
}

// Without push, nothing is sent nor expired.
func TestLiveActivityPushOff(t *testing.T) {
	e := newAdminStatusEnv(t)
	run, err := e.s.store.CreateRun("acme", "A-1", "t", "", "", protocol.StatusQueued, nil)
	if err != nil {
		t.Fatal(err)
	}
	d := store.Device{Token: "aa01", Platform: "ios", Environment: "sandbox", BundleID: "com.example.app",
		Kind: protocol.DeviceKindLiveActivity, RunID: run.ID}
	if err := e.s.store.UpsertDevice(d, time.Now().Add(-9*time.Hour)); err != nil {
		t.Fatal(err)
	}
	e.s.expireLiveActivities(time.Now())
	if ds, _ := e.s.store.ListDevices(""); len(ds) != 1 {
		t.Fatalf("tokens: %+v", ds)
	}
}
