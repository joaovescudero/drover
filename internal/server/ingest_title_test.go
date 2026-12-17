package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
)

type fakeTitleAgent struct{ out string }

func (f fakeTitleAgent) Run(context.Context, agent.Request, func(agent.Event)) (*agent.Result, error) {
	return &agent.Result{Output: f.out, Provider: "claude-code", Measured: true,
		Models: []agent.ModelUsage{{Model: "claude-haiku", InputTokens: 50, OutputTokens: 8, CostUSD: 0.002}}}, nil
}

func titleAgent(out string) func(*config.Bundle) (agent.Runner, string, error) {
	return func(*config.Bundle) (agent.Runner, string, error) { return fakeTitleAgent{out}, "", nil }
}

func TestCreateIngestTitleAuto(t *testing.T) {
	e := newIngestAuthEnv(t)
	b, _ := e.s.bundle("acme")
	b.Project.Ingest.Enabled = true
	for _, tc := range []struct {
		title, want string
		auto        bool
	}{{"", "Fix login", true}, {"  Typed title ", "Typed title", false}} {
		body, _ := json.Marshal(protocol.CreateIngestRequest{Project: "acme", Title: tc.title, Briefing: "# Fix login\nSafari loops."})
		resp, raw := rawReq(t, "POST", e.ts.URL+"/api/ingest", e.toks["admin"], body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("create: %d %s", resp.StatusCode, raw)
		}
		var in protocol.Ingest
		json.Unmarshal(raw, &in)
		if in.Title != tc.want || in.TitleAuto != tc.auto || e.ingest(in.ID).TitleAuto != tc.auto {
			t.Fatalf("%q: ingest = %+v", tc.title, in)
		}
	}
}

func TestIngestResultGeneratedTitle(t *testing.T) {
	e := newIngestAuthEnv(t)
	call := func(id string) []protocol.UsageRecord {
		return []protocol.UsageRecord{{ID: id, Step: "ingest_title", Provider: "claude-code", Model: "haiku",
			InputTokens: 50, OutputTokens: 8, CostUSD: 0.002, Measured: true, At: time.Now()}}
	}

	auto, _ := e.s.store.CreateIngest(store.NewIngest{Project: "acme", Title: "first line", Briefing: "first line\nmore", TitleAuto: true})
	e.expectClaimed("w1", auto.ID)
	res := protocol.IngestResult{Task: &model.Task{Key: "IN-1", Title: "Generated title", Internal: true}, Calls: call("u1")}
	if code, body := e.post("w1", auto.ID, res); code != 204 {
		t.Fatalf("result: %d %s", code, body)
	}
	in := e.ingest(auto.ID)
	if in.Status != "done" || in.Title != "Generated title" {
		t.Fatalf("ingest = %+v", in)
	}
	runs := e.runs("acme")
	if len(runs) != 1 || runs[0].TaskTitle != "Generated title" || runs[0].ID != in.RunID {
		t.Fatalf("runs = %+v", runs)
	}
	if code, _ := e.post("w1", auto.ID, res); code != 204 {
		t.Fatalf("resend: %d", code)
	}
	if runs := e.runs("acme"); len(runs) != 1 {
		t.Fatalf("runs after resend = %+v", runs)
	}

	typed, _ := e.s.store.CreateIngest(store.NewIngest{Project: "acme", Title: "Typed", Briefing: "b"})
	e.expectClaimed("w1", typed.ID)
	if code, _ := e.post("w1", typed.ID, protocol.IngestResult{Task: &model.Task{Key: "IN-2", Title: "Other", Internal: true}}); code != 204 {
		t.Fatal(code)
	}
	if in := e.ingest(typed.ID); in.Title != "Typed" {
		t.Fatalf("typed ingest = %+v", in)
	}

	failed, _ := e.s.store.CreateIngest(store.NewIngest{Project: "acme", Title: "x", Briefing: "x", TitleAuto: true})
	e.expectClaimed("w1", failed.ID)
	if code, _ := e.post("w1", failed.ID, protocol.IngestResult{Error: "tracker down", Calls: call("u2")}); code != 204 {
		t.Fatal(code)
	}

	resp, raw := rawReq(t, "GET", e.ts.URL+"/api/usage?project=acme", e.toks["admin"], nil)
	if resp.StatusCode != 200 {
		t.Fatalf("usage: %d %s", resp.StatusCode, raw)
	}
	var rep protocol.UsageReport
	json.Unmarshal(raw, &rep)
	if rep.Total.CostUSD < 0.0039 || rep.Total.CostUSD > 0.0041 || len(rep.Steps) != 1 || rep.Steps[0].Key != "ingest_title" {
		t.Fatalf("usage total=%+v steps=%+v", rep.Total, rep.Steps)
	}
	if len(rep.Tasks) != 1 || rep.Tasks[0].TaskKey != "Inbox" || rep.Tasks[0].Project != "acme" || rep.Tasks[0].Runs != 0 || rep.Tasks[0].Cycles != 0 {
		t.Fatalf("usage tasks = %+v", rep.Tasks)
	}
	if len(rep.Projects) != 1 || rep.Projects[0].Key != "acme" || !strings.Contains(string(raw), `"ingest_title"`) {
		t.Fatalf("usage projects = %+v", rep.Projects)
	}
}
