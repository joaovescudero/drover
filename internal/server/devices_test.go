package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
)

func storeDevice(tok, kind, run string) store.Device {
	return store.Device{Token: tok, Platform: "ios", Environment: "sandbox", BundleID: "com.example.app", Kind: kind, RunID: run}
}

func (e *adminStatusEnv) del(tok, path string) int {
	e.t.Helper()
	req, _ := http.NewRequest("DELETE", e.ts.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func validReg() map[string]any {
	return map[string]any{"token": "ABCDEF0123", "platform": "ios", "environment": "sandbox", "bundle_id": "com.example.app"}
}

func TestRegisterDevice(t *testing.T) {
	e := newAdminStatusEnv(t)
	if code := e.post(e.adminTok, "/api/devices", validReg(), nil); code != 204 {
		t.Fatalf("POST = %d, want 204", code)
	}
	ds, err := e.s.store.ListDevices("")
	if err != nil || len(ds) != 1 {
		t.Fatalf("devices = %v, %v", ds, err)
	}
	d := ds[0]
	if d.Token != "abcdef0123" || d.Kind != protocol.DeviceKindDevice || d.Platform != "ios" || d.Environment != "sandbox" || d.BundleID != "com.example.app" {
		t.Fatalf("stored %+v", d)
	}

	// Live Activity of an active run; re-registering the same token switches kind.
	run, err := e.s.store.CreateRun("acme", "A-1", "t", "", "", protocol.StatusQueued, nil)
	if err != nil {
		t.Fatal(err)
	}
	body := validReg()
	body["kind"], body["run_id"] = "liveactivity", run.ID
	if code := e.post(e.adminTok, "/api/devices", body, nil); code != 204 {
		t.Fatalf("POST liveactivity = %d", code)
	}
	ds, _ = e.s.store.ListDevices("")
	if len(ds) != 1 || ds[0].Kind != protocol.DeviceKindLiveActivity || ds[0].RunID != run.ID || !ds[0].CreatedAt.Equal(d.CreatedAt) {
		t.Fatalf("after upsert %+v", ds)
	}
}

func TestRegisterDeviceValidation(t *testing.T) {
	e := newAdminStatusEnv(t)
	run, err := e.s.store.CreateRun("acme", "A-1", "t", "", "", protocol.StatusQueued, nil)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]map[string]any{
		"empty token":     {"token": ""},
		"non-hex token":   {"token": "xyz"},
		"long token":      {"token": strings.Repeat("a", 401)},
		"platform":        {"platform": "android"},
		"environment":     {"environment": "prod"},
		"kind":            {"kind": "voip"},
		"empty bundle":    {"bundle_id": ""},
		"bad bundle":      {"bundle_id": "com.example/app"},
		"long bundle":     {"bundle_id": strings.Repeat("a", 256)},
		"la without run":  {"kind": "liveactivity"},
		"run with device": {"run_id": run.ID},
		"run with pts":    {"kind": "pushtostart", "run_id": run.ID},
		"prev on device":  {"previous_token": "ab"},
		"prev on pts":     {"kind": "pushtostart", "previous_token": "ab"},
		"prev not hex":    {"kind": "liveactivity", "run_id": run.ID, "previous_token": "xyz"},
		"prev too long":   {"kind": "liveactivity", "run_id": run.ID, "previous_token": strings.Repeat("a", 401)},
	}
	for name, over := range cases {
		body := validReg()
		for k, v := range over {
			body[k] = v
		}
		if code := e.post(e.adminTok, "/api/devices", body, nil); code != 400 {
			t.Errorf("%s: %d, want 400", name, code)
		}
	}
	req, _ := http.NewRequest("POST", e.ts.URL+"/api/devices", strings.NewReader("{"))
	req.Header.Set("Authorization", "Bearer "+e.adminTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Errorf("invalid json: %d", resp.StatusCode)
	}
	// 400 token boundary: exactly 400 hex chars is accepted.
	body := validReg()
	body["token"] = strings.Repeat("a", 400)
	if code := e.post(e.adminTok, "/api/devices", body, nil); code != 204 {
		t.Errorf("400-char token: %d, want 204", code)
	}
}

func TestRegisterDeviceRunChecks(t *testing.T) {
	e := newAdminStatusEnv(t)
	body := validReg()
	body["kind"], body["run_id"] = "liveactivity", "nope"
	if code := e.post(e.adminTok, "/api/devices", body, nil); code != 404 {
		t.Errorf("missing run: %d, want 404", code)
	}
	run, err := e.s.store.CreateRun("acme", "A-1", "t", "", "", protocol.StatusQueued, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.store.SetStatus(run.ID, []string{protocol.StatusQueued}, protocol.StatusCancelled, "", ""); err != nil {
		t.Fatal(err)
	}
	body["run_id"] = run.ID
	if code := e.post(e.adminTok, "/api/devices", body, nil); code != 409 {
		t.Errorf("terminal run: %d, want 409", code)
	}
	if ds, _ := e.s.store.ListDevices(""); len(ds) != 0 {
		t.Errorf("stored %+v", ds)
	}
}

func TestDeleteDeviceEndpoint(t *testing.T) {
	e := newAdminStatusEnv(t)
	if code := e.post(e.adminTok, "/api/devices", validReg(), nil); code != 204 {
		t.Fatal(code)
	}
	if code := e.del(e.adminTok, "/api/devices/ABCDEF0123"); code != 204 {
		t.Errorf("DELETE = %d, want 204", code)
	}
	if ds, _ := e.s.store.ListDevices(""); len(ds) != 0 {
		t.Errorf("not deleted: %+v", ds)
	}
	if code := e.del(e.adminTok, "/api/devices/abcdef0123"); code != 204 {
		t.Errorf("DELETE missing = %d, want 204", code)
	}
	if code := e.del(e.adminTok, "/api/devices/zz"); code != 400 {
		t.Errorf("DELETE non-hex = %d, want 400", code)
	}
}

func TestDevicesAuth(t *testing.T) {
	e := newAdminStatusEnv(t)
	if code := e.post("wrong", "/api/devices", validReg(), nil); code != 401 {
		t.Errorf("POST = %d, want 401", code)
	}
	if code := e.post(e.w1Tok, "/api/devices", validReg(), nil); code != 401 {
		t.Errorf("POST worker token = %d, want 401", code)
	}
	if code := e.del("", "/api/devices/abcd"); code != 401 {
		t.Errorf("DELETE = %d, want 401", code)
	}
}

func TestSweepDevicesHourly(t *testing.T) {
	e := newAdminStatusEnv(t)
	st := e.s.store
	now := time.Now()
	run, err := st.CreateRun("acme", "A-1", "t", "", "", protocol.StatusQueued, nil)
	if err != nil {
		t.Fatal(err)
	}
	old := now.Add(-61 * 24 * time.Hour)
	if err := st.UpsertDevice(storeDevice("01", protocol.DeviceKindDevice, ""), old); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertDevice(storeDevice("02", protocol.DeviceKindLiveActivity, run.ID), now); err != nil {
		t.Fatal(err)
	}
	e.s.sweepDevices(now) // first tick: runs
	if ds, _ := st.ListDevices(""); len(ds) != 1 || ds[0].Token != "02" {
		t.Fatalf("after first sweep %+v", ds)
	}
	if err := st.SetStatus(run.ID, []string{protocol.StatusQueued}, protocol.StatusCancelled, "", ""); err != nil {
		t.Fatal(err)
	}
	e.s.sweepDevices(now.Add(30 * time.Minute)) // within the hour: skipped
	if ds, _ := st.ListDevices(""); len(ds) != 1 {
		t.Fatalf("sweep ran before an hour: %+v", ds)
	}
	e.s.sweepDevices(now.Add(time.Hour)) // run ended > 10 min before
	if ds, _ := st.ListDevices(""); len(ds) != 0 {
		t.Fatalf("live activity of finished run kept: %+v", ds)
	}
}
