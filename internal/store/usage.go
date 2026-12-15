package store

import (
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/quota"
)

const usageSchema = `
CREATE TABLE IF NOT EXISTS usage (
  id TEXT PRIMARY KEY,
  run_id TEXT NOT NULL DEFAULT '',
  cycle_id TEXT NOT NULL DEFAULT '',
  project TEXT NOT NULL,
  worker_id TEXT NOT NULL DEFAULT '',
  step TEXT NOT NULL DEFAULT '',
  provider TEXT NOT NULL DEFAULT '',
  model TEXT NOT NULL DEFAULT '',
  input_tokens INTEGER NOT NULL DEFAULT 0,
  output_tokens INTEGER NOT NULL DEFAULT 0,
  cache_read_tokens INTEGER NOT NULL DEFAULT 0,
  cache_write_tokens INTEGER NOT NULL DEFAULT 0,
  cost_usd REAL NOT NULL DEFAULT 0,
  measured INTEGER NOT NULL DEFAULT 1,
  at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS usage_at ON usage(at);
CREATE INDEX IF NOT EXISTS usage_run ON usage(run_id);
CREATE INDEX IF NOT EXISTS usage_cycle ON usage(cycle_id);
`

// insertCalls stores usage records of a run or a cycle. A resent record
// (same id) is ignored, so a retried update never counts twice.
func insertCalls(db execer, runID, cycleID, project, workerID string, calls []protocol.UsageRecord) error {
	for _, c := range calls {
		if c.ID == "" {
			continue
		}
		at := c.At
		if at.IsZero() {
			at = time.Now()
		}
		_, err := db.Exec(`INSERT OR IGNORE INTO usage (id, run_id, cycle_id, project, worker_id, step, provider, model,
			input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, cost_usd, measured, at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			c.ID, runID, cycleID, project, workerID, c.Step, c.Provider, c.Model,
			c.InputTokens, c.OutputTokens, c.CacheReadTokens, c.CacheWriteTokens, c.CostUSD, c.Measured, at.UnixMilli())
		if err != nil {
			return err
		}
	}
	return nil
}

// AddCycleCalls stores the usage records an autopilot cycle reported.
func (s *Store) AddCycleCalls(cycleID, project, workerID string, calls []protocol.UsageRecord) error {
	if len(calls) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := insertCalls(tx, "", cycleID, project, workerID, calls); err != nil {
		return err
	}
	return tx.Commit()
}

// AddIngestCalls stores the usage records of an ingest (e.g. its title
// generation): no run, no cycle.
func (s *Store) AddIngestCalls(project, workerID string, calls []protocol.UsageRecord) error {
	if len(calls) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := insertCalls(tx, "", "", project, workerID, calls); err != nil {
		return err
	}
	return tx.Commit()
}

// UsageRow is one usage record joined with its run or cycle. Legacy rows
// stand for a run or cycle from before per-call capture: its whole cost at
// its last update, no tokens, no step, no model.
type UsageRow struct {
	RunID, CycleID, Project, WorkerID, Step, Provider, Model     string
	InputTokens, OutputTokens, CacheReadTokens, CacheWriteTokens int64
	CostUSD                                                      float64
	Measured, Legacy                                             bool
	At                                                           time.Time
	TaskKey, TaskTitle, Status                                   string
}

// UsageRows returns every usage row with from <= at < to.
func (s *Store) UsageRows(from, to time.Time) ([]UsageRow, error) {
	f, t := from.UnixMilli(), to.UnixMilli()
	rows, err := s.db.Query(`
SELECT u.run_id, u.cycle_id, u.project, u.worker_id, u.step, u.provider, u.model,
  u.input_tokens, u.output_tokens, u.cache_read_tokens, u.cache_write_tokens, u.cost_usd, u.measured, 0, u.at,
  COALESCE(r.task_key, ''), COALESCE(r.task_title, ''), COALESCE(r.status, c.status, '')
FROM usage u
LEFT JOIN runs r ON u.run_id != '' AND r.id = u.run_id
LEFT JOIN autopilot_cycles c ON u.cycle_id != '' AND c.id = u.cycle_id
WHERE u.at >= ? AND u.at < ?
UNION ALL
SELECT r.id, '', r.project, r.worker_id, '', '', '', 0, 0, 0, 0, r.cost_usd, 1, 1, r.updated_at,
  r.task_key, r.task_title, r.status
FROM runs r
WHERE r.cost_usd > 0 AND r.updated_at >= ? AND r.updated_at < ?
  AND NOT EXISTS (SELECT 1 FROM usage u WHERE u.run_id = r.id)
UNION ALL
SELECT '', c.id, c.project, c.worker_id, 'autopilot', '', '', 0, 0, 0, 0, c.cost_usd, 1, 1, c.started_at,
  '', '', c.status
FROM autopilot_cycles c
WHERE c.cost_usd > 0 AND c.started_at >= ? AND c.started_at < ?
  AND NOT EXISTS (SELECT 1 FROM usage u WHERE u.cycle_id = c.id)
ORDER BY 15`, f, t, f, t, f, t)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageRow
	for rows.Next() {
		var r UsageRow
		var at int64
		if err := rows.Scan(&r.RunID, &r.CycleID, &r.Project, &r.WorkerID, &r.Step, &r.Provider, &r.Model,
			&r.InputTokens, &r.OutputTokens, &r.CacheReadTokens, &r.CacheWriteTokens, &r.CostUSD, &r.Measured, &r.Legacy, &at,
			&r.TaskKey, &r.TaskTitle, &r.Status); err != nil {
			return nil, err
		}
		r.At = time.UnixMilli(at).UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

// SpentSince lists the costs of the projects with at >= since, oldest
// first: usage records, plus runs and cycles from before per-call capture
// (their whole cost at their last update), like UsageRows.
func (s *Store) SpentSince(projects []string, since time.Time) ([]quota.Spend, error) {
	if len(projects) == 0 {
		return nil, nil
	}
	in := "(" + strings.TrimSuffix(strings.Repeat("?,", len(projects)), ",") + ")"
	f := since.UnixMilli()
	var args []any
	for range 3 {
		for _, p := range projects {
			args = append(args, p)
		}
		args = append(args, f)
	}
	rows, err := s.db.Query(`
SELECT u.at, u.cost_usd FROM usage u WHERE u.project IN `+in+` AND u.at >= ? AND u.cost_usd > 0
UNION ALL
SELECT r.updated_at, r.cost_usd FROM runs r WHERE r.project IN `+in+` AND r.updated_at >= ? AND r.cost_usd > 0
  AND NOT EXISTS (SELECT 1 FROM usage u WHERE u.run_id = r.id)
UNION ALL
SELECT c.started_at, c.cost_usd FROM autopilot_cycles c WHERE c.project IN `+in+` AND c.started_at >= ? AND c.cost_usd > 0
  AND NOT EXISTS (SELECT 1 FROM usage u WHERE u.cycle_id = c.id)
ORDER BY 1`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []quota.Spend
	for rows.Next() {
		var at int64
		var c float64
		if err := rows.Scan(&at, &c); err != nil {
			return nil, err
		}
		out = append(out, quota.Spend{At: time.UnixMilli(at).UTC(), USD: c})
	}
	return out, rows.Err()
}
