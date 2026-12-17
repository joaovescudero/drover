package agent

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/quota"
	"github.com/joaovescudero/drover/internal/workspace"
)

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
	u := parseRateLimit(rateInfo(t, realRateLimitEvent))
	if u == nil || !u.HasPct || u.Pct < 33.9 || u.Pct > 34.1 || u.Window != "five_hour" || u.Status != "allowed" ||
		!u.ResetsAt.Equal(time.Unix(1796403000, 0)) {
		t.Fatalf("usage = %+v", u)
	}
}

func TestParseRateLimitHighestWindowAndStatus(t *testing.T) {
	u := parseRateLimit(json.RawMessage(`{"status":"allowed","resetsAt":100,"rateLimitType":"five_hour",
		"unifiedWindows":{"five_hour":{"utilization":0.10,"resetsAt":100},"seven_day":{"utilization":0.91,"resetsAt":900,"status":"allowed_warning"}}}`))
	if u == nil || u.Window != "seven_day" || u.Pct < 90.9 || u.Status != "allowed_warning" || u.ResetsAt.Unix() != 900 {
		t.Fatalf("usage = %+v", u)
	}
}

func TestParseRateLimitWithoutUtilization(t *testing.T) {
	u := parseRateLimit(json.RawMessage(`{"status":"rejected","resetsAt":1796403000,"rateLimitType":"five_hour"}`))
	if u == nil || u.HasPct || u.Status != "rejected" || u.ResetsAt.IsZero() {
		t.Fatalf("usage = %+v", u)
	}
	if parseRateLimit(json.RawMessage(`{}`)) != nil || parseRateLimit(nil) != nil {
		t.Fatal("empty payload must yield nil")
	}
	if u := parseRateLimit(json.RawMessage(`{"status":"allowed","utilization":0.55}`)); u == nil || math.Abs(u.Pct-55) > 1e-9 {
		t.Fatalf("usage = %+v", u)
	}
}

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
	u := parseRateLimit(json.RawMessage(`{"status":"allowed","resetsAt":900,"rateLimitType":"seven_day",
		"unifiedWindows":{"five_hour":{"utilization":0.10,"resetsAt":100,"status":"allowed"},"seven_day":{"utilization":0.91,"resetsAt":900,"status":"allowed_warning"}}}`))
	if u == nil || u.Window != "seven_day" || u.ResetsAt.Unix() != 900 {
		t.Fatalf("usage = %+v", u)
	}
	if u.FiveHourResetsAt.Unix() != 100 || u.FiveHourStatus != "allowed" {
		t.Fatalf("five hour = %v %q", u.FiveHourResetsAt, u.FiveHourStatus)
	}
	u = parseRateLimit(json.RawMessage(`{"status":"rejected","resetsAt":200,"rateLimitType":"five_hour"}`))
	if u == nil || u.FiveHourResetsAt.Unix() != 200 || u.FiveHourStatus != "rejected" {
		t.Fatalf("usage = %+v", u)
	}
	if u := parseRateLimit(rateInfo(t, realRateLimitEvent)); u == nil || u.FiveHourResetsAt.Unix() != 1796403000 {
		t.Fatalf("real = %+v", u)
	}
}

func TestParseRateLimitPerWindow(t *testing.T) {
	u := parseRateLimit(rateInfo(t, realRateLimitEvent))
	if !u.FiveHourHasPct || u.FiveHourPct < 33.9 || u.FiveHourPct > 34.1 || !u.SevenDayHasPct || u.SevenDayPct < 21.9 || u.SevenDayPct > 22.1 ||
		u.SevenDayResetsAt.Unix() != 1796652000 || u.SevenDayStatus != "allowed" {
		t.Fatalf("usage = %+v", u)
	}
	u = parseRateLimit(json.RawMessage(`{"status":"allowed","rateLimitType":"five_hour","unifiedWindows":{
		"five_hour":{"utilization":0.10,"resetsAt":100},
		"seven_day":{"utilization":0.40,"resetsAt":900,"status":"allowed"},
		"seven_day_opus":{"utilization":0.75,"resetsAt":950,"status":"allowed_warning"}}}`))
	if u.SevenDayPct != 75 || u.SevenDayResetsAt.Unix() != 950 || u.SevenDayStatus != "allowed_warning" || u.Pct != 75 || u.FiveHourPct != 10 {
		t.Fatalf("usage = %+v", u)
	}
	u = parseRateLimit(json.RawMessage(`{"status":"allowed","resetsAt":900,"rateLimitType":"seven_day","utilization":0.72}`))
	if !u.SevenDayHasPct || u.SevenDayPct != 72 || u.SevenDayResetsAt.Unix() != 900 || u.FiveHourHasPct {
		t.Fatalf("usage = %+v", u)
	}
	u = parseRateLimit(json.RawMessage(`{"status":"allowed","resetsAt":100,"rateLimitType":"five_hour","utilization":0.5}`))
	if !u.FiveHourHasPct || u.FiveHourPct != 50 || u.SevenDayHasPct {
		t.Fatalf("usage = %+v", u)
	}
	u = parseRateLimit(json.RawMessage(`{"status":"rejected","resetsAt":100,"rateLimitType":"seven_day"}`))
	if u.SevenDayHasPct || u.FiveHourHasPct || u.SevenDayStatus != "rejected" {
		t.Fatalf("usage = %+v", u)
	}
}

func TestParseRateLimitTopLevelSevenDayKeepsMax(t *testing.T) {
	u := parseRateLimit(json.RawMessage(`{"status":"allowed","resetsAt":950,"rateLimitType":"seven_day_opus","utilization":0.80,
		"unifiedWindows":{"seven_day":{"utilization":0.50,"resetsAt":900,"status":"allowed"}}}`))
	if u.SevenDayPct != 80 || u.SevenDayResetsAt.Unix() != 950 {
		t.Fatalf("usage = %+v", u)
	}
}

const schemaRateLimitEventOverCap = `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1796403000,"rateLimitType":"five_hour","unifiedWindows":{"five_hour":{"utilization":1.05,"resetsAt":1796403000,"status":"rejected"},"seven_day":{"utilization":0.40,"resetsAt":1796652000,"status":"allowed"}}}}`

const schemaRateLimitEventTopLevel = `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning","resetsAt":1796403000,"rateLimitType":"five_hour","utilization":0.91}}`

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestParseRateLimitUtilizationIsFraction(t *testing.T) {
	for _, c := range []struct {
		v, want float64
	}{{0, 0}, {0.01, 1}, {0.999, 99.9}, {1, 100}, {1.05, 105}, {1.5, 150}} {
		v := strconv.FormatFloat(c.v, 'g', -1, 64)
		for _, window := range []string{"five_hour", "seven_day"} {
			u := parseRateLimit(json.RawMessage(`{"status":"allowed","rateLimitType":"` + window + `","utilization":` + v + `}`))
			if u == nil || !u.HasPct || !near(u.Pct, c.want) {
				t.Fatalf("top-level %s %s: %+v", window, v, u)
			}
			if window == "five_hour" && (!u.FiveHourHasPct || !near(u.FiveHourPct, c.want) || u.SevenDayHasPct) {
				t.Fatalf("top-level five_hour %s: %+v", v, u)
			}
			if window == "seven_day" && (!u.SevenDayHasPct || !near(u.SevenDayPct, c.want) || u.FiveHourHasPct) {
				t.Fatalf("top-level seven_day %s: %+v", v, u)
			}
		}
		u := parseRateLimit(json.RawMessage(`{"status":"allowed","unifiedWindows":{"five_hour":{"utilization":` + v + `,"resetsAt":100},"seven_day":{"utilization":` + v + `,"resetsAt":900}}}`))
		if u == nil || !u.FiveHourHasPct || !near(u.FiveHourPct, c.want) || !u.SevenDayHasPct || !near(u.SevenDayPct, c.want) || !near(u.Pct, c.want) {
			t.Fatalf("windows %s: %+v", v, u)
		}
	}
	u := parseRateLimit(json.RawMessage(`{"status":"allowed","unifiedWindows":{"five_hour":{"utilization":1.2,"resetsAt":100},"seven_day":{"utilization":0.9,"resetsAt":900}}}`))
	if u == nil || !near(u.FiveHourPct, 120) || !near(u.Pct, 120) || u.Window != "five_hour" || u.ResetsAt.Unix() != 100 {
		t.Fatalf("over cap = %+v", u)
	}
}

func TestParseRateLimitSchemaFixtures(t *testing.T) {
	u := parseRateLimit(rateInfo(t, schemaRateLimitEventOverCap))
	if u == nil || !near(u.FiveHourPct, 105) || !near(u.Pct, 105) || u.Window != "five_hour" || u.Status != "rejected" ||
		u.FiveHourStatus != "rejected" || !near(u.SevenDayPct, 40) {
		t.Fatalf("over cap = %+v", u)
	}
	u = parseRateLimit(rateInfo(t, schemaRateLimitEventTopLevel))
	if u == nil || !near(u.Pct, 91) || !near(u.FiveHourPct, 91) || u.Status != "allowed_warning" || u.SevenDayHasPct {
		t.Fatalf("top-level = %+v", u)
	}
}

func TestOverCapUtilizationBlocksQuota(t *testing.T) {
	u := parseRateLimit(json.RawMessage(`{"status":"allowed","unifiedWindows":{"five_hour":{"utilization":1.05,"resetsAt":` +
		strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10) + `,"status":"allowed"}}}`))
	st := quota.Evaluate(quota.Input{Caps: quota.Caps{Max5hPct: 90}, Usage: u, Now: time.Now()})
	if !st.Blocked || st.Window != model.WindowFiveHour || !st.FiveHour.Blocked || !near(st.FiveHour.Pct, 105) {
		t.Fatalf("state = %+v", st)
	}
}
