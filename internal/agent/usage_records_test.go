package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/workspace"
)

func runFakeClaudeResult(t *testing.T, result string) *Result {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho '"+result+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := (&workspace.Env{}).Clone().Set("PATH", os.Getenv("PATH"))
	c := &ClaudeCode{cfg: config.AIConfig{Binary: bin, PermissionMode: "acceptEdits", Model: "opus"}, env: env, redact: func(s string) string { return s }}
	res, err := c.Run(context.Background(), Request{Prompt: "hi", Dir: dir}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// Per-model usage from modelUsage becomes one record per model, sorted.
func TestClaudeCodeModelUsageRecords(t *testing.T) {
	res := runFakeClaudeResult(t, `{"type":"result","subtype":"success","result":"ok","total_cost_usd":0.75,`+
		`"usage":{"input_tokens":30,"output_tokens":700,"cache_read_input_tokens":9000,"cache_creation_input_tokens":1200},`+
		`"modelUsage":{"claude-sonnet":{"inputTokens":20,"outputTokens":600,"cacheReadInputTokens":8000,"cacheCreationInputTokens":1000,"costUSD":0.7},`+
		`"claude-haiku":{"inputTokens":10,"outputTokens":100,"cacheReadInputTokens":1000,"cacheCreationInputTokens":200,"costUSD":0.05}}}`)
	recs := res.Records("implement")
	if len(recs) != 2 || recs[0].Model != "claude-haiku" || recs[1].Model != "claude-sonnet" {
		t.Fatalf("records = %+v", recs)
	}
	s := recs[1]
	if s.Provider != "claude-code" || s.Step != "implement" || !s.Measured || s.InputTokens != 20 || s.OutputTokens != 600 ||
		s.CacheReadTokens != 8000 || s.CacheWriteTokens != 1000 || s.CostUSD != 0.7 || s.ID == "" || s.ID == recs[0].ID || s.At.IsZero() {
		t.Fatalf("sonnet record = %+v", s)
	}
}

// Without modelUsage the totals go under the requested model.
func TestClaudeCodeUsageTotalsOnly(t *testing.T) {
	res := runFakeClaudeResult(t, `{"type":"result","subtype":"success","result":"ok","total_cost_usd":0.2,`+
		`"usage":{"input_tokens":5,"output_tokens":50,"cache_read_input_tokens":500,"cache_creation_input_tokens":60}}`)
	recs := res.Records("refine")
	if len(recs) != 1 || recs[0].Model != "opus" || recs[0].CacheWriteTokens != 60 || recs[0].CostUSD != 0.2 || !recs[0].Measured {
		t.Fatalf("records = %+v", recs)
	}
}

// A provider that reports nothing yields one unmeasured record, never a
// measured $0.
func TestRecordsUnmeasured(t *testing.T) {
	recs := (&Result{Provider: "command"}).Records("implement")
	if len(recs) != 1 || recs[0].Measured || recs[0].Provider != "command" || recs[0].CostUSD != 0 {
		t.Fatalf("records = %+v", recs)
	}
	if (*Result)(nil).Records("x") != nil {
		t.Fatal("nil result must give no records")
	}
}
