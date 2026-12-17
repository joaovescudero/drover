package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

func dev(tok, kind, run string) Device {
	return Device{Token: tok, Platform: protocol.DevicePlatformIOS, Environment: protocol.DeviceEnvSandbox,
		BundleID: "com.example.app", Kind: kind, RunID: run}
}

func deviceByToken(t *testing.T, s *Store, tok string) (Device, bool) {
	t.Helper()
	ds, err := s.queryDevices("")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range ds {
		if d.Token == tok {
			return d, true
		}
	}
	return Device{}, false
}

func TestDeviceSchemaReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	s, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReplaceDevice(dev("ab", protocol.DeviceKindDevice, ""), "", time.UnixMilli(1000)); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(path, Options{})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()
	if _, ok := deviceByToken(t, s, "ab"); !ok {
		t.Fatal("device lost on reopen")
	}
}

func TestUpsertDevice(t *testing.T) {
	s := openTest(t)
	t1, t2 := time.UnixMilli(1_000_000), time.UnixMilli(2_000_000)
	if _, err := s.ReplaceDevice(dev("abcdef", protocol.DeviceKindDevice, ""), "", t1); err != nil {
		t.Fatal(err)
	}
	d, ok := deviceByToken(t, s, "abcdef")
	if !ok {
		t.Fatal("token not stored")
	}
	if !d.CreatedAt.Equal(t1) || !d.LastSeenAt.Equal(t1) || !d.LastRegisteredAt.Equal(t1) {
		t.Fatalf("timestamps = %+v", d)
	}

	run, err := s.CreateRun(NewRun{Project: "acme", Task: model.Task{Key: "A-1", Title: "t"}, Status: model.StatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	up := dev("abcdef", protocol.DeviceKindLiveActivity, run.ID)
	up.Platform, up.Environment, up.BundleID = protocol.DevicePlatformMacOS, protocol.DeviceEnvProduction, "com.example.mac"
	if _, err := s.ReplaceDevice(up, "", t2); err != nil {
		t.Fatal(err)
	}
	all, _ := s.queryDevices("")
	if len(all) != 1 {
		t.Fatalf("rows = %d, want 1", len(all))
	}
	d = all[0]
	if !d.CreatedAt.Equal(t1) {
		t.Errorf("created_at changed: %v", d.CreatedAt)
	}
	if !d.LastSeenAt.Equal(t2) || !d.LastRegisteredAt.Equal(t2) {
		t.Errorf("last_* not refreshed: %+v", d)
	}
	if d.Kind != protocol.DeviceKindLiveActivity || d.RunID != run.ID || d.Platform != "macos" ||
		d.Environment != "production" || d.BundleID != "com.example.mac" {
		t.Errorf("fields not updated: %+v", d)
	}
}

func TestDeleteDevice(t *testing.T) {
	s := openTest(t)
	s.ReplaceDevice(dev("aa", protocol.DeviceKindDevice, ""), "", time.Now())
	if ok, err := s.DeleteDevice("aa"); err != nil || !ok {
		t.Fatalf("delete = %v, %v", ok, err)
	}
	if ok, err := s.DeleteDevice("aa"); err != nil || ok {
		t.Fatalf("second delete = %v, %v", ok, err)
	}
}

func TestDeleteDeviceIfStale(t *testing.T) {
	s := openTest(t)
	reg := time.UnixMilli(5_000)
	for _, c := range []struct {
		ts   time.Time
		want bool
	}{
		{reg.Add(-time.Millisecond), false},
		{reg, false},
		{reg.Add(time.Millisecond), true},
	} {
		if _, err := s.ReplaceDevice(dev("ff", protocol.DeviceKindDevice, ""), "", reg); err != nil {
			t.Fatal(err)
		}
		ok, err := s.DeleteDeviceIfStale("ff", c.ts)
		if err != nil || ok != c.want {
			t.Errorf("ts=%d: deleted=%v err=%v, want %v", c.ts.UnixMilli(), ok, err, c.want)
		}
		if _, exists := deviceByToken(t, s, "ff"); exists == c.want {
			t.Errorf("ts=%d: exists=%v", c.ts.UnixMilli(), exists)
		}
	}
}

func TestSweepStaleDevices(t *testing.T) {
	s := openTest(t)
	now := time.Now()
	s.ReplaceDevice(dev("01", protocol.DeviceKindDevice, ""), "", now.Add(-61*24*time.Hour))
	s.ReplaceDevice(dev("02", protocol.DeviceKindPushToStart, ""), "", now.Add(-61*24*time.Hour))
	s.ReplaceDevice(dev("03", protocol.DeviceKindDevice, ""), "", now.Add(-59*24*time.Hour))
	n, err := s.SweepStaleDevices(now.Add(-60 * 24 * time.Hour))
	if err != nil || n != 2 {
		t.Fatalf("sweep = %d, %v; want 2", n, err)
	}
	if _, ok := deviceByToken(t, s, "03"); !ok {
		t.Error("recent token swept")
	}
}

func TestDeleteFinishedLiveActivities(t *testing.T) {
	s := openTest(t)
	now := time.Now()
	mk := func(key, status string, updated time.Time) string {
		r, err := s.CreateRun(NewRun{Project: "acme", Task: model.Task{Key: key, Title: "t"}, Status: model.StatusQueued})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE runs SET status=?, updated_at=? WHERE id=?`, status, updated.UnixMilli(), r.ID); err != nil {
			t.Fatal(err)
		}
		return r.ID
	}
	active := mk("A-1", model.StatusRunning, now.Add(-time.Hour))
	recent := mk("A-2", model.StatusSucceeded, now.Add(-time.Minute))
	old := mk("A-3", model.StatusFailed, now.Add(-time.Hour))
	oldCancelled := mk("A-4", model.StatusCancelled, now.Add(-time.Hour))
	la := protocol.DeviceKindLiveActivity
	s.ReplaceDevice(dev("a1", la, active), "", now)
	s.ReplaceDevice(dev("a2", la, recent), "", now)
	s.ReplaceDevice(dev("a3", la, old), "", now)
	s.ReplaceDevice(dev("a4", la, oldCancelled), "", now)
	s.ReplaceDevice(dev("a5", la, "no-such-run"), "", now)
	s.ReplaceDevice(dev("d1", protocol.DeviceKindDevice, ""), "", now)
	s.ReplaceDevice(dev("p1", protocol.DeviceKindPushToStart, ""), "", now)

	n, err := s.DeleteFinishedLiveActivities(now.Add(-10 * time.Minute))
	if err != nil || n != 3 {
		t.Fatalf("deleted = %d, %v; want 3", n, err)
	}
	for tok, want := range map[string]bool{"a1": true, "a2": true, "a3": false, "a4": false, "a5": false, "d1": true, "p1": true} {
		if _, ok := deviceByToken(t, s, tok); ok != want {
			t.Errorf("%s exists=%v, want %v", tok, ok, want)
		}
	}
}

func TestListDevicesByKind(t *testing.T) {
	s := openTest(t)
	now := time.Now()
	s.ReplaceDevice(dev("01", protocol.DeviceKindDevice, ""), "", now)
	s.ReplaceDevice(dev("02", protocol.DeviceKindPushToStart, ""), "", now)
	s.ReplaceDevice(dev("03", protocol.DeviceKindDevice, ""), "", now)
	other := dev("04", protocol.DeviceKindDevice, "")
	other.BundleID = "com.other.app"
	s.ReplaceDevice(other, "", now)
	for kind, want := range map[string]int{"device": 2, "pushtostart": 1, "liveactivity": 0} {
		ds, err := s.ListDevices(kind, "com.example.app")
		if err != nil || len(ds) != want {
			t.Errorf("ListDevices(%q) = %d, %v; want %d", kind, len(ds), err, want)
		}
	}
}

func TestReplaceDevice(t *testing.T) {
	s := openTest(t)
	la := protocol.DeviceKindLiveActivity
	for _, d := range []Device{dev("a1", la, "r1"), dev("b1", la, "r2"), dev("c1", protocol.DeviceKindDevice, "")} {
		if _, err := s.ReplaceDevice(d, "", time.UnixMilli(1000)); err != nil {
			t.Fatal(err)
		}
	}
	ok, err := s.ReplaceDevice(dev("a2", la, "r1"), "a1", time.UnixMilli(5000))
	if err != nil || !ok {
		t.Fatalf("replace: %v %v", ok, err)
	}
	if _, ok := deviceByToken(t, s, "a1"); ok {
		t.Error("a1 kept")
	}
	if d, _ := deviceByToken(t, s, "a2"); d.CreatedAt.UnixMilli() != 1000 || d.LastRegisteredAt.UnixMilli() != 5000 {
		t.Errorf("a2: %+v", d)
	}
	for _, prev := range []string{"b1", "c1", "zz"} {
		ok, err := s.ReplaceDevice(dev("a3", la, "r1"), prev, time.UnixMilli(6000))
		if err != nil || ok {
			t.Fatalf("replace %s: %v %v", prev, ok, err)
		}
		if _, ok := deviceByToken(t, s, prev); !ok && prev != "zz" {
			t.Errorf("%s deleted", prev)
		}
	}
	if d, _ := deviceByToken(t, s, "a3"); d.CreatedAt.UnixMilli() != 6000 {
		t.Errorf("a3 created_at %d", d.CreatedAt.UnixMilli())
	}
	if _, err := s.ReplaceDevice(dev("a3", la, "r1"), "a2", time.UnixMilli(7000)); err != nil {
		t.Fatal(err)
	}
	if d, _ := deviceByToken(t, s, "a3"); d.CreatedAt.UnixMilli() != 1000 {
		t.Errorf("a3 created_at after replace %d", d.CreatedAt.UnixMilli())
	}
}

func TestListLiveActivitiesCreatedBefore(t *testing.T) {
	s := openTest(t)
	la := protocol.DeviceKindLiveActivity
	s.ReplaceDevice(dev("a1", la, "r1"), "", time.UnixMilli(1000))
	s.ReplaceDevice(dev("b1", la, "r2"), "", time.UnixMilli(3000))
	s.ReplaceDevice(dev("c1", protocol.DeviceKindPushToStart, ""), "", time.UnixMilli(1000))
	ds, err := s.ListLiveActivitiesCreatedBefore(time.UnixMilli(2000))
	if err != nil || len(ds) != 1 || ds[0].Token != "a1" || ds[0].RunID != "r1" {
		t.Fatalf("%+v %v", ds, err)
	}
}
