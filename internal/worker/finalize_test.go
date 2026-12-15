package worker

import (
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/protocol"
)

// TestFinalizeRetries: the final run update follows postResult's rules:
// temporary failures (5xx, 429, transport) are retried, 409 and other 4xx
// stop after one attempt.
func TestFinalizeRetries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		codes []int
		calls int
	}{
		{"retry 5xx", []int{500, 500, 204}, 3},
		{"429", []int{429, 204}, 2},
		{"dropped connection", []int{0, 204}, 2},
		{"409", []int{409}, 1},
		{"400", []int{400}, 1},
		{"404", []int{404}, 1},
		{"gives up", []int{500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 204}, finalizeAttempts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rs := newResultServer(t, "/api/worker/runs/r1/update", tc.codes...)
			lb := &logBuf{}
			rep := newReporter(client.New(rs.srv.URL, strings.Repeat("t", 20)), "r1")
			rep.log = slog.New(slog.NewTextHandler(lb, nil))
			rep.backoff = time.Millisecond
			rep.redact = func(s string) string { return strings.ReplaceAll(s, "sekret", "***") }
			rep.finalize(protocol.StatusFailed, "boom sekret", failureInfo{kind: protocol.FailureTask})
			rep.Close()
			if got := rs.count(); got != tc.calls {
				t.Fatalf("calls = %d, want %d; log:\n%s", got, tc.calls, lb)
			}
			rs.mu.Lock()
			defer rs.mu.Unlock()
			for _, b := range rs.bodies {
				var u protocol.RunUpdate
				if err := json.Unmarshal(b, &u); err != nil {
					t.Fatal(err)
				}
				if u.Status != protocol.StatusFailed || u.Message != "boom ***" || u.FailureKind != protocol.FailureTask {
					t.Fatalf("sent update = %+v", u)
				}
			}
		})
	}
}
