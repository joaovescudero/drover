package store

import (
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/quota"
)

var usageSchema = schema{ddl: `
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
`}

func (s *Store) insertCalls(db execer, runID, cycleID, project, workerID string, calls []protocol.UsageRecord) error {
	for _, c := range calls {
		if c.ID == "" {
			continue
		}
		at := c.At
		if at.IsZero() {
			at = s.now()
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

func (s *Store) AddCalls(cycleID, project, workerID string, calls []protocol.UsageRecord) error {
	if len(calls) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.insertCalls(tx, "", cycleID, project, workerID, calls); err != nil {
		return err
	}
	return tx.Commit()
}

type UsageRow struct {
	RunID, CycleID, Project, WorkerID, Step, Provider, Model     string
	InputTokens, OutputTokens, CacheReadTokens, CacheWriteTokens int64
	CostUSD                                                      float64
	Measured, Legacy                                             bool
	At                                                           time.Time
	TaskKey, TaskTitle, Status                                   string
}

const costRows = `
SELECT u.run_id, u.cycle_id, u.project, u.worker_id, u.step, u.provider, u.model,
  u.input_tokens, u.output_tokens, u.cache_read_tokens, u.cache_write_tokens, u.cost_usd, u.measured, 0 AS legacy, u.at,
  COALESCE(r.task_key, '') AS task_key, COALESCE(r.task_title, '') AS task_title, COALESCE(r.status, c.status, '') AS status
FROM usage u
LEFT JOIN runs r ON u.run_id != '' AND r.id = u.run_id
LEFT JOIN autopilot_cycles c ON u.cycle_id != '' AND c.id = u.cycle_id
UNION ALL
SELECT r.id, '', r.project, r.worker_id, '', '', '', 0, 0, 0, 0, r.cost_usd, 1, 1, r.updated_at,
  r.task_key, r.task_title, r.status
FROM runs r
WHERE r.cost_usd > 0 AND NOT EXISTS (SELECT 1 FROM usage u WHERE u.run_id = r.id)
UNION ALL
SELECT '', c.id, c.project, c.worker_id, '` + protocol.StepAutopilot + `', '', '', 0, 0, 0, 0, c.cost_usd, 1, 1, c.started_at,
  '', '', c.status
FROM autopilot_cycles c
WHERE c.cost_usd > 0 AND NOT EXISTS (SELECT 1 FROM usage u WHERE u.cycle_id = c.id)`

func (s *Store) UsageRows(from, to time.Time) ([]UsageRow, error) {
	return queryAll(s.db, func(sc scanner) (UsageRow, error) {
		var r UsageRow
		var at int64
		err := sc.Scan(&r.RunID, &r.CycleID, &r.Project, &r.WorkerID, &r.Step, &r.Provider, &r.Model,
			&r.InputTokens, &r.OutputTokens, &r.CacheReadTokens, &r.CacheWriteTokens, &r.CostUSD, &r.Measured, &r.Legacy, &at,
			&r.TaskKey, &r.TaskTitle, &r.Status)
		r.At = time.UnixMilli(at).UTC()
		return r, err
	}, `SELECT * FROM (`+costRows+`) WHERE at >= ? AND at < ? ORDER BY at`, from.UnixMilli(), to.UnixMilli())
}

func (s *Store) SpentSince(projects []string, since time.Time) ([]quota.Spend, error) {
	if len(projects) == 0 {
		return nil, nil
	}
	var args []any
	q := `SELECT at, cost_usd FROM (` + costRows + `) WHERE project IN (` + placeholders(projects, &args) + `) AND at >= ? AND cost_usd > 0 ORDER BY at`
	return queryAll(s.db, func(sc scanner) (quota.Spend, error) {
		var at int64
		var sp quota.Spend
		err := sc.Scan(&at, &sp.USD)
		sp.At = time.UnixMilli(at).UTC()
		return sp, err
	}, q, append(args, since.UnixMilli())...)
}
