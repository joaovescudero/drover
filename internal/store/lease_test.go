package store

import (
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

func TestLeasesOutlastHeartbeats(t *testing.T) {
	for name, d := range map[string]time.Duration{
		"run": RunLease, "sticky": RunSticky, "cycle": CycleLease, "close": closeLease, "ingest": ingestLease,
	} {
		if d < 6*protocol.HeartbeatInterval {
			t.Errorf("%s lease %s spans fewer than 6 heartbeats (%s)", name, d, protocol.HeartbeatInterval)
		}
	}
}
