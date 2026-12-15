package engine

import (
	"math"
	"testing"

	"github.com/joaovescudero/drover/internal/agent"
)

// A resumed Claude Code session reports its running totals: each call counts
// only what it added, so a run that continues one session N times is not
// charged the session N times (initech run 261211: $187 for ~$80).
func TestCallShareOfResumedSession(t *testing.T) {
	e := &Engine{State: &State{}}
	steps := []struct {
		resumed string
		total   float64
		out     int64
		want    float64
		wantOut int64
	}{
		{"", 18.91, 1000, 18.91, 1000}, // new session: its own cost
		{"s", 20.15, 1100, 1.24, 100},  // resumed: the difference
		{"s", 20.51, 1150, 0.36, 50},
		{"other", 2.00, 10, 2.00, 10}, // unknown session: as reported
	}
	sum := 0.0
	for i, s := range steps {
		res := &agent.Result{SessionID: "s", CostUSD: s.total, Cumulative: s.resumed != "", Measured: true,
			Models: []agent.ModelUsage{{Model: "opus", OutputTokens: s.out, CostUSD: s.total}}}
		if s.resumed == "other" {
			res.SessionID = "other"
		}
		e.callShare(s.resumed, res)
		if math.Abs(res.CostUSD-s.want) > 1e-9 || res.Models[0].OutputTokens != s.wantOut ||
			math.Abs(res.Models[0].CostUSD-s.want) > 1e-9 {
			t.Errorf("call %d: cost %.4f out %d, want %.4f %d", i, res.CostUSD, res.Models[0].OutputTokens, s.want, s.wantOut)
		}
		sum += res.CostUSD
	}
	if math.Abs(sum-22.51) > 1e-9 {
		t.Errorf("run cost %.4f, want 22.51 (20.51 of session s + 2.00)", sum)
	}
}
