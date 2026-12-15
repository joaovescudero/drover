package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

// TestCheckRunOS: the os: label of the refreshed task is checked before the
// workflow starts. Another OS calls requeue-os and ends the execution with
// errRequeuedOS (no terminal update); an invalid label is a task failure;
// the same OS records the requirement when the run did not have it yet.
func TestCheckRunOS(t *testing.T) {
	old := workerOS
	workerOS = "linux"
	t.Cleanup(func() { workerOS = old })

	var mu sync.Mutex
	var calls []string
	var bodies []protocol.RequeueOSRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls = append(calls, r.URL.Path)
		if strings.HasSuffix(r.URL.Path, "/requeue-os") {
			var req protocol.RequeueOSRequest
			json.Unmarshal(b, &req)
			bodies = append(bodies, req)
		}
		mu.Unlock()
		w.WriteHeader(204)
	}))
	t.Cleanup(srv.Close)
	api := client.New(srv.URL, strings.Repeat("t", 20))
	w := &Worker{api: api, log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	for _, tc := range []struct {
		name       string
		labels     []string
		column     string
		wantErr    func(error) bool
		wantCall   bool
		wantReq    bool
		wantColumn string
	}{
		{"no label", []string{"bug"}, "", func(err error) bool { return err == nil }, false, false, ""},
		{"same os, known", []string{"os:linux"}, "linux", func(err error) bool { return err == nil }, false, false, ""},
		{"same os, unknown to the run", []string{"OS:Linux"}, "", func(err error) bool { return err == nil }, true, false, "linux"},
		{"other os", []string{"os:macos"}, "", func(err error) bool { return errors.Is(err, errRequeuedOS) }, true, true, "darwin"},
		{"invalid", []string{"os:windows"}, "", func(err error) bool {
			var le *model.OSLabelError
			return errors.As(err, &le) && classify(protocol.StatusFailed, err).kind == protocol.FailureTask
		}, false, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			calls, bodies = nil, nil
			mu.Unlock()
			rep := newReporter(api, "r1")
			err := w.checkRunOS(context.Background(), &protocol.Run{ID: "r1", RequiresOS: tc.column}, tc.labels, rep)
			rep.Close()
			if !tc.wantErr(err) {
				t.Fatalf("err = %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			got := false
			for _, c := range calls {
				if c == "/api/worker/runs/r1/requeue-os" {
					got = true
				}
				if c == "/api/worker/runs/r1/update" {
					t.Fatalf("terminal update sent: %v", calls)
				}
			}
			if got != tc.wantCall {
				t.Fatalf("requeue-os called = %v, want %v (%v)", got, tc.wantCall, calls)
			}
			if tc.wantCall {
				if len(bodies) != 1 || bodies[0].RequiresOS != tc.wantColumn || bodies[0].Requeue == nil || *bodies[0].Requeue != tc.wantReq {
					t.Fatalf("body = %+v", bodies)
				}
			}
		})
	}
}
