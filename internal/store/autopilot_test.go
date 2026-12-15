package store

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"

	_ "modernc.org/sqlite"
)

func openTemp(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestCycleClaimLeaseExpiry(t *testing.T) {
	s := openTemp(t)
	c, err := s.ClaimCycle("p", "w1", time.Minute)
	if err != nil || c == nil || c.Status != protocol.CycleRunning || c.WorkerID != "w1" {
		t.Fatalf("claim = %+v, %v", c, err)
	}
	if c2, err := s.ClaimCycle("p", "w2", time.Minute); err != nil || c2 != nil {
		t.Fatalf("second claim must fail while running: %+v %v", c2, err)
	}
	if c3, _ := s.ClaimCycle("other", "w2", time.Minute); c3 == nil {
		t.Fatal("other project must be claimable")
	}
	// renew then expire
	if err := s.RenewCycles("w1", []string{c.ID}, -time.Second); err != nil {
		t.Fatal(err)
	}
	if ps, err := s.ExpireCycles(); err != nil || len(ps) != 1 || ps[0] != "p" {
		t.Fatalf("expire = %v %v", ps, err)
	}
	got, _ := s.GetCycle(c.ID)
	if got.Status != protocol.CycleFailed || got.Error == "" {
		t.Fatalf("expired cycle = %+v", got)
	}
	if err := s.FinishCycle(c.ID, "w1", protocol.CycleDone, "", "", nil, 0); err == nil {
		t.Fatal("finishing an expired cycle must fail")
	}
	c4, _ := s.ClaimCycle("p", "w2", time.Minute)
	if c4 == nil {
		t.Fatal("claim after expiry")
	}
	if err := s.FinishCycle(c4.ID, "w1", protocol.CycleDone, "", "", nil, 0); err == nil {
		t.Fatal("another worker must not finish the cycle")
	}
	if err := s.FinishCycle(c4.ID, "w2", protocol.CycleDone, "ok", "", []protocol.AutopilotFinding{{Title: "x"}}, 0.4); err != nil {
		t.Fatal(err)
	}
	last, _ := s.LastFinishedCycle("p")
	if last.ID != c4.ID || len(last.Findings) != 1 || last.CostUSD != 0.4 {
		t.Fatalf("last = %+v", last)
	}
	streak, _ := s.FailedStreak("p", 2)
	if streak {
		t.Fatal("streak with a done cycle")
	}
	for i := 0; i < 2; i++ {
		c, _ := s.ClaimCycle("p", "w", time.Minute)
		s.FinishCycle(c.ID, "w", protocol.CycleFailed, "", "boom", nil, 0)
	}
	if streak, _ = s.FailedStreak("p", 2); !streak {
		t.Fatal("2 failures in a row not detected")
	}
	time.Sleep(2 * time.Millisecond)
	s.SetAutopilotPaused("p", false, "") // resume restarts the streak
	if streak, _ = s.FailedStreak("p", 2); streak {
		t.Fatal("streak must restart after resume")
	}
}

func TestRecordSkipCollapses(t *testing.T) {
	s := openTemp(t)
	s.RecordSkip("p", "quota", "85%")
	s.RecordSkip("p", "quota", "86%")
	s.RecordSkip("p", "task_limit", "3 active")
	list, _ := s.ListCycles("p", 10)
	if len(list) != 2 || list[0].Reason != "task_limit" || list[1].Summary != "86%" {
		t.Fatalf("cycles = %+v", list)
	}
}

func TestAutopilotTasksAndDedupe(t *testing.T) {
	s := openTemp(t)
	c, _ := s.ClaimCycle("p", "w", time.Minute)
	in, err := s.CreateIngestFrom("p", "Fix flaky test", "b", []string{"autopilot"}, "autopilot", "app")
	if err != nil || in.Source != "autopilot" || in.Repo != "app" {
		t.Fatalf("ingest = %+v %v", in, err)
	}
	if err := s.AddFinding("p", "flaky", "Fix flaky test", "fix flaky test", c.ID, in.ID); err != nil {
		t.Fatal(err)
	}
	since := time.Now().Add(-time.Hour)
	if dup, _ := s.FindingDuplicate("p", "other", "fix flaky test", since); !dup {
		t.Fatal("title duplicate not detected")
	}
	if dup, _ := s.FindingDuplicate("p", "flaky", "zzz", since); !dup {
		t.Fatal("fingerprint duplicate not detected")
	}
	if n, _ := s.AutopilotActive("p"); n != 1 {
		t.Fatalf("active = %d", n)
	}
	if n, _ := s.CycleOpenTasks(c.ID); n != 1 {
		t.Fatalf("open = %d", n)
	}
	// ingest -> run -> finished
	s.ClaimIngests("w", []string{"p"})
	run, _ := s.CreateRun("p", "IN-1", "Fix flaky test", "", "app", protocol.StatusQueued, nil)
	s.SetRunSource(run.ID, "autopilot")
	s.FinishIngest(in.ID, "w", "IN-1", "", run.ID, "")
	if n, _ := s.CycleOpenTasks(c.ID); n != 1 {
		t.Fatalf("open with queued run = %d", n)
	}
	if runs, _ := s.ListRunsBy("p", "", "autopilot", 10); len(runs) != 1 || runs[0].Source != "autopilot" {
		t.Fatalf("autopilot runs = %+v", runs)
	}
	if runs, _ := s.ListRunsBy("p", "", "manual", 10); len(runs) != 0 {
		t.Fatalf("manual runs = %+v", runs)
	}
	if err := s.SetStatus(run.ID, []string{protocol.StatusQueued}, protocol.StatusSucceeded, "", ""); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.CycleOpenTasks(c.ID); n != 0 {
		t.Fatalf("open after success = %d", n)
	}
	if n, _ := s.AutopilotActive("p"); n != 0 {
		t.Fatalf("active after success = %d", n)
	}
	// still a duplicate inside the window, not after it
	if dup, _ := s.FindingDuplicate("p", "flaky", "", since); !dup {
		t.Fatal("closed finding inside window must dedupe")
	}
	if dup, _ := s.FindingDuplicate("p", "flaky", "", time.Now().Add(time.Hour)); dup {
		t.Fatal("closed finding outside window must not dedupe")
	}
	if n, _ := s.AutopilotCreatedSince("p", since); n != 1 {
		t.Fatalf("created today = %d", n)
	}
	tasks, _ := s.CycleTasks(c.ID)
	if len(tasks) != 1 || tasks[0].RunID != run.ID || tasks[0].RunStatus != protocol.StatusSucceeded {
		t.Fatalf("tasks = %+v", tasks)
	}
	recent, _ := s.RecentFindings("p", since, 10)
	if len(recent) != 1 {
		t.Fatalf("recent = %v", recent)
	}
}

func TestAutopilotStateAndUsage(t *testing.T) {
	s := openTemp(t)
	st, err := s.GetAutopilotState("p")
	if err != nil || st.Paused || st.Usage != nil {
		t.Fatalf("zero state = %+v %v", st, err)
	}
	pct := 50.0
	s.SetAutopilotOverrides("p", config.LimitOverrides{MaxUsagePct: &pct})
	s.SetAutopilotPaused("p", true, "manual")
	s.SetAutopilotRunNow("p", true)
	now := time.Now().UTC()
	s.SetUsage("p", &model.Usage{Pct: 40, HasPct: true, At: now})
	s.SetUsage("p", &model.Usage{Pct: 10, HasPct: true, At: now.Add(-time.Minute)}) // older: ignored
	st, _ = s.GetAutopilotState("p")
	if !st.Paused || st.PausedReason != "manual" || !st.RunNow || *st.Overrides.MaxUsagePct != 50 || st.Usage.Pct != 40 {
		t.Fatalf("state = %+v usage=%+v", st, st.Usage)
	}
}

func TestProjectCostSince(t *testing.T) {
	s := openTemp(t)
	r, _ := s.CreateRun("p", "K-1", "", "", "", protocol.StatusQueued, nil)
	s.db.Exec(`UPDATE runs SET cost_usd=1.5 WHERE id=?`, r.ID)
	c, _ := s.ClaimCycle("p", "w", time.Minute)
	s.FinishCycle(c.ID, "w", protocol.CycleDone, "", "", nil, 0.5)
	if v, _ := s.ProjectCostSince("p", time.Now().Add(-time.Hour)); v != 2 {
		t.Fatalf("cost = %v", v)
	}
	if v, _ := s.ProjectCostSince("p", time.Now().Add(time.Hour)); v != 0 {
		t.Fatalf("future cost = %v", v)
	}
}

// TestMigrateExistingDB opens a database created before autopilot existed.
func TestMigrateExistingDB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE ingests (id TEXT PRIMARY KEY, project TEXT NOT NULL, title TEXT NOT NULL DEFAULT '',
		briefing TEXT NOT NULL, labels TEXT NOT NULL DEFAULT '[]', status TEXT NOT NULL, worker_id TEXT NOT NULL DEFAULT '',
		task_key TEXT NOT NULL DEFAULT '', task_url TEXT NOT NULL DEFAULT '', run_id TEXT NOT NULL DEFAULT '',
		error TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
		INSERT INTO ingests (id, project, briefing, status, created_at, updated_at) VALUES ('old','p','b','done',1,1);`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	for i := 0; i < 2; i++ { // idempotent
		s, err := Open(path)
		if err != nil {
			t.Fatalf("open #%d: %v", i, err)
		}
		in, err := s.GetIngest("old")
		if err != nil || in.Source != "inbox" || in.Repo != "" || in.TitleAuto {
			t.Fatalf("migrated ingest = %+v %v", in, err)
		}
		var tj string
		if err := s.db.QueryRow(`SELECT task_json FROM ingests WHERE id='old'`).Scan(&tj); err != nil || tj != "" {
			t.Fatalf("task_json = %q %v", tj, err)
		}
		s.Close()
	}
}
