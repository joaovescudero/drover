package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

type pingEnv struct {
	cfg   *Config
	s     *Server
	admin *client.Client
	w1    *client.Client
	loc   *time.Location
}

func pingYAML(id, ping string) string {
	return `id: ` + id + `
hosts: [w1]
tracker: {type: github_issues, owner: o, repo: r, token: secret:T}
ai: {subscription: {id: max}, ping: ` + ping + `}
repos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]
`
}

// newPingEnv: alpha and beta share the subscription "max" and both ping at
// 06:00 São Paulo; gamma has its own login and no schedule.
func newPingEnv(t *testing.T, alphaPing string) *pingEnv {
	t.Helper()
	root := t.TempDir()
	for id, y := range map[string]string{
		"alpha": pingYAML("alpha", alphaPing),
		"beta":  pingYAML("beta", `{enabled: true, times: ["06:00"], tz: America/Sao_Paulo}`),
		"gamma": strings.Replace(pingYAML("gamma", `{enabled: false}`), "subscription: {id: max}, ", "", 1),
	} {
		writeFile(t, filepath.Join(root, "projects", id, "project.yaml"), y)
		writeFile(t, filepath.Join(root, "projects", id, "workflow.yaml"), "steps:\n  - {id: gate, type: approval}\n")
	}
	t.Setenv("T_GA", strings.Repeat("a", 20))
	t.Setenv("T_GW1", strings.Repeat("b", 20))
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_GA", Workers: map[string]string{"w1": "osenv:T_GW1"}}
	e := &pingEnv{cfg: cfg}
	e.loc, _ = time.LoadLocation("America/Sao_Paulo")
	e.restart(t)
	return e
}

// restart opens a new server on the same data dir (persisted ping state).
func (e *pingEnv) restart(t *testing.T) {
	t.Helper()
	s, err := New(e.cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"alpha", "beta", "gamma"} {
		if _, ok := s.bundle(id); !ok {
			t.Fatalf("%s not loaded: %v", id, s.projects[id].err)
		}
	}
	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)
	e.s, e.admin, e.w1 = s, client.New(ts.URL, strings.Repeat("a", 20)), client.New(ts.URL, strings.Repeat("b", 20))
}

func (e *pingEnv) at(hh, mm int) time.Time { return time.Date(2026, 12, 7, hh, mm, 0, 0, e.loc) }

func (e *pingEnv) beat(now time.Time) []string {
	var resp protocol.HeartbeatResponse
	e.s.heartbeatPings("w1", []string{"alpha", "beta", "gamma"}, &resp, now)
	return resp.UsagePing
}

func (e *pingEnv) last(t *testing.T) string {
	t.Helper()
	r, err := e.s.store.LastPing("max")
	if err != nil || r == nil {
		t.Fatalf("last ping: %v %v", r, err)
	}
	return r.Result
}

const sixAM = `{enabled: true, times: ["06:00"], tz: America/Sao_Paulo}`

func TestPingSlotOncePerSubscription(t *testing.T) {
	e := newPingEnv(t, sixAM)
	if got := e.beat(e.at(5, 59)); got != nil {
		t.Fatalf("before the slot: %v", got)
	}
	// alpha and beta share "max": one ping for both
	if got := e.beat(e.at(6, 10)); !slices.Equal(got, []string{"alpha"}) {
		t.Fatalf("due: %v", got)
	}
	if e.last(t) != protocol.PingSent {
		t.Fatal(e.last(t))
	}
	if got := e.beat(e.at(6, 11)); got != nil {
		t.Fatalf("second heartbeat pinged again: %v", got)
	}
	// a restart of the server keeps the slot taken
	e.restart(t)
	if got := e.beat(e.at(6, 20)); got != nil {
		t.Fatalf("after restart: %v", got)
	}
	// the worker reports the outcome on its next heartbeat
	e.s.notePings("w1", []string{"alpha", "beta"}, map[string]protocol.PingResult{"alpha": {Result: protocol.PingOK, At: e.at(6, 11)}})
	st := e.s.pingStatuses(e.at(6, 21))
	for _, p := range []string{"alpha", "beta"} {
		g := st[p]
		if g == nil || g.LastResult != protocol.PingOK || !g.LastAt.Equal(e.at(6, 11)) || g.Subscription != "max" ||
			!g.Next.Equal(e.at(6, 0).AddDate(0, 0, 1)) {
			t.Fatalf("%s status = %+v", p, g)
		}
	}
	if st["gamma"] == nil || st["gamma"].Enabled || st["gamma"].LastResult != "" {
		t.Fatalf("gamma = %+v", st["gamma"])
	}
	// next day, same time: a new slot
	if got := e.beat(e.at(6, 5).AddDate(0, 0, 1)); !slices.Equal(got, []string{"alpha"}) {
		t.Fatalf("next day: %v", got)
	}
}

func TestPingSlotMissedWhenOffline(t *testing.T) {
	e := newPingEnv(t, sixAM)
	if got := e.beat(e.at(6, 31)); got != nil {
		t.Fatalf("past the tolerance: %v", got)
	}
	if e.last(t) != protocol.PingMissed {
		t.Fatal(e.last(t))
	}
	if got := e.beat(e.at(7, 0)); got != nil {
		t.Fatalf("missed slot recovered: %v", got)
	}
}

func TestPingSkipIfActive(t *testing.T) {
	e := newPingEnv(t, sixAM)
	// beta's reading shows the shared window open until 09:00
	e.s.store.SetUsage("beta", &model.Usage{Status: "allowed", At: e.at(5, 50), FiveHourResetsAt: e.at(9, 0), FiveHourStatus: "allowed"})
	if got := e.beat(e.at(6, 1)); got != nil {
		t.Fatalf("pinged an open window: %v", got)
	}
	if e.last(t) != protocol.PingSkippedActive {
		t.Fatal(e.last(t))
	}
	if g := e.s.pingStatuses(e.at(6, 2))["alpha"]; !g.FiveHourResetsAt.Equal(e.at(9, 0)) {
		t.Fatalf("five hour = %+v", g)
	}
	// a manual ping ignores skip_if_active
	e.s.store.RequestPing("alpha", e.at(6, 2))
	if got := e.beat(e.at(6, 3)); !slices.Equal(got, []string{"alpha"}) {
		t.Fatalf("manual: %v", got)
	}
}

func TestPingStaleReadingCountsAsClosed(t *testing.T) {
	e := newPingEnv(t, sixAM)
	// window "open" until 07:00 but read 6h ago: not trusted
	e.s.store.SetUsage("alpha", &model.Usage{Status: "allowed", At: e.at(0, 0), FiveHourResetsAt: e.at(7, 0)})
	if got := e.beat(e.at(6, 0)); !slices.Equal(got, []string{"alpha"}) {
		t.Fatalf("stale reading blocked the ping: %v", got)
	}
}

func TestPingSkipIfActiveOff(t *testing.T) {
	e := newPingEnv(t, `{enabled: true, times: ["06:00"], tz: America/Sao_Paulo, skip_if_active: false}`)
	e.s.store.SetUsage("alpha", &model.Usage{Status: "allowed", At: e.at(5, 50), FiveHourResetsAt: e.at(9, 0)})
	// beta (skip on) is the one that would skip, but alpha comes first and pings
	if got := e.beat(e.at(6, 1)); !slices.Equal(got, []string{"alpha"}) {
		t.Fatalf("skip_if_active false: %v", got)
	}
}

func TestPingManualEndpoint(t *testing.T) {
	e := newPingEnv(t, `{enabled: false}`)
	ctx := t.Context()
	_, err := e.admin.Do(ctx, "POST", "/api/projects/alpha/ping", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "nenhum worker online para este projeto") || !strings.Contains(err.Error(), "409") {
		t.Fatalf("no worker: %v", err)
	}
	if _, err := e.admin.Do(ctx, "POST", "/api/projects/nope/ping", nil, nil); err == nil {
		t.Fatal("unknown project accepted")
	}
	// w1 comes online
	var hb protocol.HeartbeatResponse
	if _, err := e.w1.Do(ctx, "POST", "/api/worker/heartbeat", protocol.HeartbeatRequest{Hostname: "h"}, &hb); err != nil {
		t.Fatal(err)
	}
	if len(hb.UsagePing) != 0 {
		t.Fatalf("unexpected ping: %v", hb.UsagePing)
	}
	var out map[string]any
	if _, err := e.admin.Do(ctx, "POST", "/api/projects/alpha/ping", nil, &out); err != nil || out["worker"] != "w1" {
		t.Fatalf("manual ping: %v %v", out, err)
	}
	if g := e.s.pingStatuses(time.Now())["alpha"]; !g.Pending {
		t.Fatalf("not pending: %+v", g)
	}
	hb = protocol.HeartbeatResponse{}
	if _, err := e.w1.Do(ctx, "POST", "/api/worker/heartbeat", protocol.HeartbeatRequest{Hostname: "h"}, &hb); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(hb.UsagePing, []string{"alpha"}) {
		t.Fatalf("heartbeat ping = %v", hb.UsagePing)
	}
	// the result comes with the next heartbeat; a failure is kept with its message
	hb = protocol.HeartbeatResponse{}
	if _, err := e.w1.Do(ctx, "POST", "/api/worker/heartbeat", protocol.HeartbeatRequest{Hostname: "h",
		Pings: map[string]protocol.PingResult{"alpha": {Result: protocol.PingFailed, Detail: "rejected: subscription limit reached", At: time.Now()}}}, &hb); err != nil {
		t.Fatal(err)
	}
	if len(hb.UsagePing) != 0 {
		t.Fatalf("retried: %v", hb.UsagePing)
	}
	var ps []protocol.ProjectInfo
	if _, err := e.admin.Do(ctx, "GET", "/api/projects", nil, &ps); err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if p.ID != "alpha" {
			continue
		}
		if p.Ping == nil || p.Ping.LastResult != protocol.PingFailed || !strings.Contains(p.Ping.LastDetail, "rejected") || p.Ping.Pending {
			t.Fatalf("status = %+v", p.Ping)
		}
	}
}

func TestPingNotForAPIKey(t *testing.T) {
	e := newPingEnv(t, sixAM)
	b, _ := e.s.bundle("gamma")
	b.Project.AI.APIKey = "secret:K" // in-memory: an API-key login has no 5h window
	if e.s.pingStatuses(time.Now())["gamma"] != nil {
		t.Fatal("api key project has a ping status")
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/projects/gamma/ping", nil)
	req.SetPathValue("id", "gamma")
	e.s.hPing(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code = %d", rec.Code)
	}
}

func TestPingSlotsDST(t *testing.T) {
	ny, _ := time.LoadLocation("America/New_York")
	c := &config.PingConfig{Enabled: true, Times: []string{"02:30", "06:00"}, TZ: "America/New_York"}
	// 2026-03-08: clocks jump from 02:00 to 03:00 in New York
	now := time.Date(2026, 3, 8, 6, 10, 0, 0, ny)
	var keys []string
	for _, s := range pingSlots(c, now) {
		keys = append(keys, s.key)
	}
	if !slices.Equal(keys, []string{"2026-03-07 06:00", "2026-03-08 06:00"}) {
		t.Fatalf("slots = %v", keys)
	}
	if n := nextPing(c, time.Date(2026, 3, 7, 23, 0, 0, 0, ny)); !n.Equal(time.Date(2026, 3, 8, 6, 0, 0, 0, ny)) {
		t.Fatalf("next = %v", n)
	}
	// UTC default
	if n := nextPing(&config.PingConfig{Enabled: true, Times: []string{"11:05"}}, time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)); !n.Equal(time.Date(2026, 1, 2, 11, 5, 0, 0, time.UTC)) {
		t.Fatalf("next utc = %v", n)
	}
}
