package worker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
)

func TestCleanTitle(t *testing.T) {
	long := strings.Repeat("word ", 20)
	for in, want := range map[string]string{
		"Add AI-generated title to the Inbox":                       "Add AI-generated title to the Inbox",
		"\n\n  \"Generate a title with AI for briefings\".  \nmore": "Generate a title with AI for briefings",
		"# Título: **Corrigir login no Safari**":                    "Corrigir login no Safari",
		"# Title: **Fix login on Safari**":                          "Fix login on Safari",
		"Title: `Fix the CI cache`.":                                "Fix the CI cache",
		"> - “Migrate the database”":                                "Migrate the database",
		"":                                                          "",
		"  \n ** \n":                                                "",
		"\"\"":                                                      "",
	} {
		if got := cleanTitle(in); got != want {
			t.Errorf("cleanTitle(%q) = %q, want %q", in, got, want)
		}
	}
	got := cleanTitle(long)
	if r := []rune(got); len(r) > maxTitleRunes || !strings.HasSuffix(got, "…") {
		t.Fatalf("long title = %q (%d runes)", got, len([]rune(got)))
	}
}

func TestTitleBriefing(t *testing.T) {
	got := titleBriefing("see ![print](attachment:att_abc) and [the doc](https://x.y/z) <!-- drover:attachment:att_abc -->")
	if got != "see [image] and the doc" {
		t.Fatalf("got %q", got)
	}
	if r := []rune(titleBriefing(strings.Repeat("a", 20000))); len(r) > maxTitleBrief+5 {
		t.Fatalf("not cut: %d", len(r))
	}
}

// titleWorker is an ingest worker whose title runner is f.
func titleWorker(t *testing.T, rs *resultServer, f *pingRunnerFake) (*Worker, *logBuf, *fakeTracker, protocol.Ingest) {
	w, lb, tr, in := ingestWorker(t, rs)
	w.slots = newSlotSem(1)
	w.TitleAgent = func(*config.Bundle) (agent.Runner, string, error) { return f, "/tmp/x", nil }
	in.Source, in.TitleAuto, in.Title = protocol.SourceInbox, true, "first line of the briefing"
	in.Briefing = "first line of the briefing\nwe need X so that Y"
	return w, lb, tr, in
}

func lastResult(t *testing.T, rs *resultServer) protocol.IngestResult {
	t.Helper()
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if len(rs.bodies) != 1 {
		t.Fatalf("results delivered = %d", len(rs.bodies))
	}
	var res protocol.IngestResult
	if err := json.Unmarshal(rs.bodies[0], &res); err != nil {
		t.Fatal(err)
	}
	return res
}

func measured(out string) *agent.Result {
	return &agent.Result{Output: out, Provider: "claude-code", Measured: true,
		Models: []agent.ModelUsage{{Model: "claude-haiku", InputTokens: 100, OutputTokens: 9, CostUSD: 0.001}}}
}

func TestIngestGeneratedTitle(t *testing.T) {
	rs := newResultServer(t, "/ingest/in1/result")
	f := &pingRunnerFake{res: measured("Título: \"Do X for Y\".")}
	w, _, tr, in := titleWorker(t, rs, f)
	w.processIngestItem(context.Background(), in)

	res := lastResult(t, rs)
	if res.Task == nil || res.Task.Title != "Do X for Y" || tr.createN != 1 {
		t.Fatalf("task = %+v, create = %d", res.Task, tr.createN)
	}
	if len(res.Calls) != 1 || res.Calls[0].Step != stepIngestTitle || res.Calls[0].CostUSD != 0.001 {
		t.Fatalf("calls = %+v", res.Calls)
	}
	if f.req.Model != "haiku" || !strings.Contains(f.req.Prompt, "we need X so that Y") || f.req.Timeout == 0 {
		t.Fatalf("request = %+v", f.req)
	}
}

func TestIngestGeneratedTitleInternalTask(t *testing.T) {
	rs := newResultServer(t, "/ingest/in1/result")
	f := &pingRunnerFake{res: measured("Do X for Y")}
	w, _, tr, in := titleWorker(t, rs, f)
	no := false
	w.bundles["p"].Project.ExternalWrites.TaskCreate = &no
	w.processIngestItem(context.Background(), in)

	res := lastResult(t, rs)
	if res.Task == nil || !res.Task.Internal || res.Task.Title != "Do X for Y" || tr.createN != 0 {
		t.Fatalf("task = %+v, create = %d", res.Task, tr.createN)
	}
}

func TestIngestTitleNotGenerated(t *testing.T) {
	for name, mod := range map[string]func(*protocol.Ingest){
		"typed":        func(in *protocol.Ingest) { in.TitleAuto = false },
		"autopilot":    func(in *protocol.Ingest) { in.Source = protocol.SourceAutopilot },
		"error_report": func(in *protocol.Ingest) { in.Source = protocol.SourceErrorReport },
	} {
		rs := newResultServer(t, "/ingest/in1/result")
		f := &pingRunnerFake{res: measured("Other")}
		w, _, _, in := titleWorker(t, rs, f)
		mod(&in)
		w.processIngestItem(context.Background(), in)
		res := lastResult(t, rs)
		if f.calls.Load() != 0 || res.Task == nil || res.Task.Title != in.Title || len(res.Calls) != 0 {
			t.Fatalf("%s: calls=%d task=%+v usage=%v", name, f.calls.Load(), res.Task, res.Calls)
		}
	}
}

func TestIngestTitleFallback(t *testing.T) {
	for name, f := range map[string]*pingRunnerFake{
		"error":    {err: errors.New("claude exited 1")},
		"is_error": {res: &agent.Result{Output: "usage limit reached", IsError: true, Provider: "claude-code"}},
		"empty":    {res: measured("  \n\"\"\n")},
	} {
		rs := newResultServer(t, "/ingest/in1/result")
		w, lb, tr, in := titleWorker(t, rs, f)
		w.processIngestItem(context.Background(), in)
		res := lastResult(t, rs)
		if res.Error != "" || res.Task == nil || res.Task.Title != "first line of the briefing" || tr.createN != 1 {
			t.Fatalf("%s: result = %+v", name, res)
		}
		if !strings.Contains(lb.String(), "level=WARN") || !strings.Contains(lb.String(), "ingest title") {
			t.Fatalf("%s: no warning: %s", name, lb.String())
		}
	}
	// A failed runner build keeps the fallback too, with no call recorded.
	rs := newResultServer(t, "/ingest/in1/result")
	w, _, _, in := titleWorker(t, rs, &pingRunnerFake{})
	w.TitleAgent = func(*config.Bundle) (agent.Runner, string, error) { return nil, "", errors.New("no login") }
	w.processIngestItem(context.Background(), in)
	if res := lastResult(t, rs); res.Task == nil || res.Task.Title != in.Title || len(res.Calls) != 0 {
		t.Fatalf("result = %+v", res)
	}
}
