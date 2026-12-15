package main

import (
	"testing"

	"github.com/joaovescudero/drover/internal/protocol"
)

func TestSetWorkerKeyAutoUpdate(t *testing.T) {
	var ws protocol.WorkerSettings
	if err := setWorkerKey(&ws, "auto_update", "false"); err != nil || ws.AutoUpdate == nil || *ws.AutoUpdate {
		t.Fatalf("auto_update=false: %v %v", err, ws.AutoUpdate)
	}
	if err := setWorkerKey(&ws, "auto_update", "yaml"); err != nil || ws.AutoUpdate != nil {
		t.Fatalf("auto_update=yaml: %v %v", err, ws.AutoUpdate)
	}
	if err := setWorkerKey(&ws, "auto_update", "maybe"); err == nil {
		t.Fatal("accepted a non-bool")
	}
}

func TestUpdateLine(t *testing.T) {
	for _, c := range []struct {
		w    protocol.Worker
		want string
	}{
		{protocol.Worker{}, "-"},
		{protocol.Worker{UpdateState: protocol.WorkerUpdated}, "up to date"},
		{protocol.Worker{UpdateState: protocol.WorkerPending, Update: &protocol.UpdateStatus{Waiting: 2}}, "pending (waiting for 2 step(s))"},
		{protocol.Worker{UpdateState: protocol.WorkerFailed, UpdateError: "sha256 mismatch"}, "failed: sha256 mismatch"},
		{protocol.Worker{UpdateState: protocol.WorkerNoBinary, OS: "freebsd", Arch: "amd64"}, "no binary for freebsd/amd64"},
	} {
		if got := updateLine(c.w); got != c.want {
			t.Errorf("%+v: %q, want %q", c.w, got, c.want)
		}
	}
}
