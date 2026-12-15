package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/workspace"
)

// Real output of Claude Code 2.1.336 (`claude -p --output-format stream-json --verbose`).
const realRateLimitEvent = `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":1796403000,"rateLimitType":"five_hour","overageStatus":"rejected","overageDisabledReason":"org_level_disabled","isUsingOverage":false,"unifiedWindows":{"five_hour":{"utilization":0.34,"resetsAt":1796403000,"status":"allowed"},"seven_day":{"utilization":0.22,"resetsAt":1796652000,"status":"allowed"}}},"uuid":"fc1c7568-3dc2-42c4-a1f6-3bb4481e4213","session_id":"56c384e8-fd0b-48ca-8c5f-c764abe47983"}`

func rateInfo(t *testing.T, line string) json.RawMessage {
	t.Helper()
	var m streamMsg
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatal(err)
	}
	return m.RateLimitInfo
}

func TestParseRateLimitReal(t *testing.T) {
	u := ParseRateLimit(rateInfo(t, realRateLimitEvent))
	if u == nil || !u.HasPct || u.Pct < 33.9 || u.Pct > 34.1 || u.Window != "five_hour" || u.Status != "allowed" ||
		!u.ResetsAt.Equal(time.Unix(1796403000, 0)) {
		t.Fatalf("usage = %+v", u)
	}
}

func TestParseRateLimitHighestWindowAndStatus(t *testing.T) {
	u := ParseRateLimit(json.RawMessage(`{"status":"allowed","resetsAt":100,"rateLimitType":"five_hour",
		"unifiedWindows":{"five_hour":{"utilization":0.10,"resetsAt":100},"seven_day":{"utilization":0.91,"resetsAt":900,"status":"allowed_warning"}}}`))
	if u == nil || u.Window != "seven_day" || u.Pct < 90.9 || u.Status != "allowed_warning" || u.ResetsAt.Unix() != 900 {
		t.Fatalf("usage = %+v", u)
	}
}

func TestParseRateLimitWithoutUtilization(t *testing.T) {
	// headless/API-key mode: only status and reset time are reported
	u := ParseRateLimit(json.RawMessage(`{"status":"rejected","resetsAt":1796403000,"rateLimitType":"five_hour"}`))
	if u == nil || u.HasPct || u.Status != "rejected" || u.ResetsAt.IsZero() {
		t.Fatalf("usage = %+v", u)
	}
	if ParseRateLimit(json.RawMessage(`{}`)) != nil || ParseRateLimit(nil) != nil {
		t.Fatal("empty payload must yield nil")
	}
	// top-level utilization already in percent
	if u := ParseRateLimit(json.RawMessage(`{"status":"allowed","utilization":55}`)); u == nil || u.Pct != 55 {
		t.Fatalf("usage = %+v", u)
	}
}

// TestClaudeCodeEmitsUsage runs a fake `claude` that prints stream-json.
func TestClaudeCodeEmitsUsage(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "claude")
	script := "#!/bin/sh\ncat >/dev/null\necho '{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":\"s1\"}'\necho '" + realRateLimitEvent +
		"'\necho '{\"type\":\"result\",\"subtype\":\"success\",\"session_id\":\"s1\",\"result\":\"ok\",\"total_cost_usd\":0.5,\"num_turns\":1}'\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	env, _ := workspace.NewEnv(&config.Project{ID: "p"}, workspace.NewLayout(dir, "p"), nil)
	c := &ClaudeCode{cfg: config.AIConfig{Binary: bin, PermissionMode: "default"}, env: env, redact: func(s string) string { return s }}
	var seen int
	res, err := c.Run(context.Background(), Request{Prompt: "hi", Dir: dir}, func(e Event) {
		if e.Kind == "usage" && e.Usage != nil {
			seen++
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen != 1 || res.Usage == nil || res.Usage.Window != "five_hour" || res.CostUSD != 0.5 {
		t.Fatalf("seen=%d res=%+v usage=%+v", seen, res, res.Usage)
	}
}

func TestParseRateLimitKeepsFiveHourWindow(t *testing.T) {
	u := ParseRateLimit(json.RawMessage(`{"status":"allowed","resetsAt":900,"rateLimitType":"seven_day",
		"unifiedWindows":{"five_hour":{"utilization":0.10,"resetsAt":100,"status":"allowed"},"seven_day":{"utilization":0.91,"resetsAt":900,"status":"allowed_warning"}}}`))
	if u == nil || u.Window != "seven_day" || u.ResetsAt.Unix() != 900 {
		t.Fatalf("usage = %+v", u)
	}
	if u.FiveHourResetsAt.Unix() != 100 || u.FiveHourStatus != "allowed" {
		t.Fatalf("five hour = %v %q", u.FiveHourResetsAt, u.FiveHourStatus)
	}
	// Only the top-level fields (no unifiedWindows) for a five_hour event.
	u = ParseRateLimit(json.RawMessage(`{"status":"rejected","resetsAt":200,"rateLimitType":"five_hour"}`))
	if u == nil || u.FiveHourResetsAt.Unix() != 200 || u.FiveHourStatus != "rejected" {
		t.Fatalf("usage = %+v", u)
	}
	if u := ParseRateLimit(rateInfo(t, realRateLimitEvent)); u == nil || u.FiveHourResetsAt.Unix() != 1796403000 {
		t.Fatalf("real = %+v", u)
	}
}

func TestParseRateLimitPerWindow(t *testing.T) {
	u := ParseRateLimit(rateInfo(t, realRateLimitEvent))
	if !u.FiveHourHasPct || u.FiveHourPct < 33.9 || u.FiveHourPct > 34.1 || !u.SevenDayHasPct || u.SevenDayPct < 21.9 || u.SevenDayPct > 22.1 ||
		u.SevenDayResetsAt.Unix() != 1796652000 || u.SevenDayStatus != "allowed" {
		t.Fatalf("usage = %+v", u)
	}
	// seven_day_opus above seven_day becomes the 7-day reading; Pct stays the max
	u = ParseRateLimit(json.RawMessage(`{"status":"allowed","rateLimitType":"five_hour","unifiedWindows":{
		"five_hour":{"utilization":0.10,"resetsAt":100},
		"seven_day":{"utilization":0.40,"resetsAt":900,"status":"allowed"},
		"seven_day_opus":{"utilization":0.75,"resetsAt":950,"status":"allowed_warning"}}}`))
	if u.SevenDayPct != 75 || u.SevenDayResetsAt.Unix() != 950 || u.SevenDayStatus != "allowed_warning" || u.Pct != 75 || u.FiveHourPct != 10 {
		t.Fatalf("usage = %+v", u)
	}
	// only the top-level utilization: it goes to the window in rateLimitType
	u = ParseRateLimit(json.RawMessage(`{"status":"allowed","resetsAt":900,"rateLimitType":"seven_day","utilization":0.72}`))
	if !u.SevenDayHasPct || u.SevenDayPct != 72 || u.SevenDayResetsAt.Unix() != 900 || u.FiveHourHasPct {
		t.Fatalf("usage = %+v", u)
	}
	u = ParseRateLimit(json.RawMessage(`{"status":"allowed","resetsAt":100,"rateLimitType":"five_hour","utilization":0.5}`))
	if !u.FiveHourHasPct || u.FiveHourPct != 50 || u.SevenDayHasPct {
		t.Fatalf("usage = %+v", u)
	}
	// without utilization: no per-window %
	u = ParseRateLimit(json.RawMessage(`{"status":"rejected","resetsAt":100,"rateLimitType":"seven_day"}`))
	if u.SevenDayHasPct || u.FiveHourHasPct || u.SevenDayStatus != "rejected" {
		t.Fatalf("usage = %+v", u)
	}
}

func TestParseRateLimitTopLevelSevenDayKeepsMax(t *testing.T) {
	u := ParseRateLimit(json.RawMessage(`{"status":"allowed","resetsAt":950,"rateLimitType":"seven_day_opus","utilization":0.80,
		"unifiedWindows":{"seven_day":{"utilization":0.50,"resetsAt":900,"status":"allowed"}}}`))
	if u.SevenDayPct != 80 || u.SevenDayResetsAt.Unix() != 950 {
		t.Fatalf("usage = %+v", u)
	}
}
