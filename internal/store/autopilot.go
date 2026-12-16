package store

import (
	"database/sql"
	"errors"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/textutil"
)

var autopilotSchema = `
CREATE TABLE IF NOT EXISTS autopilot_cycles (
  id TEXT PRIMARY KEY,
  project TEXT NOT NULL,
  status TEXT NOT NULL,            -- running | done | failed | skipped
  reason TEXT NOT NULL DEFAULT '',
  worker_id TEXT NOT NULL DEFAULT '',
  started_at INTEGER NOT NULL,
  finished_at INTEGER NOT NULL DEFAULT 0,
  summary TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '',
  findings_json TEXT NOT NULL DEFAULT '[]',
  cost_usd REAL NOT NULL DEFAULT 0,
  lease_until INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS autopilot_cycles_project ON autopilot_cycles(project, started_at);
CREATE UNIQUE INDEX IF NOT EXISTS autopilot_one_running ON autopilot_cycles(project) WHERE status=` + lit(protocol.CycleRunning) + `;
CREATE TABLE IF NOT EXISTS autopilot_findings (
  project TEXT NOT NULL,
  fingerprint TEXT NOT NULL,
  title TEXT NOT NULL,
  title_norm TEXT NOT NULL,
  cycle_id TEXT NOT NULL DEFAULT '',
  ingest_id TEXT NOT NULL DEFAULT '',
  task_key TEXT NOT NULL DEFAULT '',
  run_id TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'created',
  created_at INTEGER NOT NULL,
  PRIMARY KEY (project, fingerprint)
);
CREATE INDEX IF NOT EXISTS autopilot_findings_cycle ON autopilot_findings(cycle_id);
CREATE INDEX IF NOT EXISTS autopilot_findings_ingest ON autopilot_findings(ingest_id);
CREATE TABLE IF NOT EXISTS autopilot_state (
  project TEXT PRIMARY KEY,
  paused INTEGER NOT NULL DEFAULT 0,
  paused_reason TEXT NOT NULL DEFAULT '',
  run_now INTEGER NOT NULL DEFAULT 0,
  overrides_json TEXT NOT NULL DEFAULT '{}',
  usage_json TEXT NOT NULL DEFAULT '',
  usage_at INTEGER NOT NULL DEFAULT 0,
  resumed_at INTEGER NOT NULL DEFAULT 0
);
`

type AutopilotState struct {
	Paused       bool
	PausedReason string
	RunNow       bool
	Usage        *model.Usage
}

func ensureState(db execer, project string) error {
	_, err := db.Exec(`INSERT OR IGNORE INTO autopilot_state (project) VALUES (?)`, project)
	return err
}

func (s *Store) GetAutopilotState(project string) (*AutopilotState, error) {
	return getAutopilotState(s.db, project)
}

func getAutopilotState(db queryer, project string) (*AutopilotState, error) {
	st := &AutopilotState{}
	var paused, runNow int
	err := db.QueryRow(`SELECT paused, paused_reason, run_now, usage_json FROM autopilot_state WHERE project=?`, project).
		Scan(&paused, &st.PausedReason, &runNow, jsonCol(&st.Usage))
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	st.Paused, st.RunNow = paused == 1, runNow == 1
	return st, nil
}

func (s *Store) SetAutopilotPaused(project string, paused bool, reason string) error {
	if err := ensureState(s.db, project); err != nil {
		return err
	}
	if paused {
		_, err := s.db.Exec(`UPDATE autopilot_state SET paused=1, paused_reason=? WHERE project=?`, reason, project)
		return err
	}
	_, err := s.db.Exec(`UPDATE autopilot_state SET paused=0, paused_reason='', resumed_at=? WHERE project=?`, s.Now().UnixMilli(), project)
	return err
}

func (s *Store) SetAutopilotRunNow(project string, v bool) error {
	if err := ensureState(s.db, project); err != nil {
		return err
	}
	_, err := s.db.Exec(`UPDATE autopilot_state SET run_now=? WHERE project=?`, v, project)
	return err
}

func (s *Store) migrateLimitOverrides() error {
	type row struct {
		project string
		o       config.LimitOverrides
	}
	rows, err := queryAll(s.db, func(sc scanner) (row, error) {
		var r row
		return r, sc.Scan(&r.project, jsonCol(&r.o))
	}, `SELECT project, overrides_json FROM autopilot_state WHERE overrides_json NOT IN ('', '{}', 'null')`)
	if err != nil {
		return err
	}
	for _, r := range rows {
		ps, err := s.ProjectSettings(r.project)
		if err != nil {
			return err
		}
		ps.SetLimits(r.o, false)
		if _, err := s.SetProjectSettings(r.project, ps); err != nil {
			return err
		}
		if _, err := s.db.Exec(`UPDATE autopilot_state SET overrides_json='{}' WHERE project=?`, r.project); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) Usage(project string) (*model.Usage, error) {
	var u *model.Usage
	err := s.db.QueryRow(`SELECT usage_json FROM autopilot_state WHERE project=?`, project).Scan(jsonCol(&u))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return u, err
}

func (s *Store) SetUsage(project string, u *model.Usage) error {
	if u == nil || u.At.IsZero() {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := ensureState(tx, project); err != nil {
		return err
	}
	st, err := getAutopilotState(tx, project)
	if err != nil {
		return err
	}
	if st.Usage != nil && st.Usage.At.Before(u.At) {
		u = model.MergeUsage(st.Usage, u)
	}
	if _, err := tx.Exec(`UPDATE autopilot_state SET usage_json=?, usage_at=? WHERE project=? AND usage_at < ?`,
		jsonCol(u), u.At.UnixMilli(), project, u.At.UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

const cycleCols = `id, project, status, reason, worker_id, started_at, finished_at, summary, error, findings_json, cost_usd, lease_until`

func scanCycle(sc scanner) (*protocol.AutopilotCycle, error) {
	var c protocol.AutopilotCycle
	var st, fin, lease int64
	err := sc.Scan(&c.ID, &c.Project, &c.Status, &c.Reason, &c.WorkerID, &st, &fin, &c.Summary, &c.Error, jsonCol(&c.Findings), &c.CostUSD, &lease)
	if err != nil {
		return nil, err
	}
	c.StartedAt = time.UnixMilli(st).UTC()
	if fin > 0 {
		c.FinishedAt = time.UnixMilli(fin).UTC()
	}
	if lease > 0 {
		c.LeaseUntil = time.UnixMilli(lease).UTC()
	}
	return &c, nil
}

var expireCycleSQL = `UPDATE autopilot_cycles SET status=` + lit(protocol.CycleFailed) + `, error='worker lease expired', finished_at=?, lease_until=0
	WHERE status=` + lit(protocol.CycleRunning) + ` AND lease_until < ?`

func (s *Store) ClaimCycle(project, workerID string, leaseFor time.Duration) (*protocol.AutopilotCycle, error) {
	ms := s.Now().UnixMilli()
	if _, err := s.db.Exec(expireCycleSQL+` AND project=?`, ms, ms, project); err != nil {
		return nil, err
	}
	id := newID()
	now := s.Now()
	_, err := s.db.Exec(`INSERT INTO autopilot_cycles (id, project, status, worker_id, started_at, lease_until) VALUES (?,?,?,?,?,?)`,
		id, project, protocol.CycleRunning, workerID, now.UnixMilli(), now.Add(leaseFor).UnixMilli())
	if isUnique(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.GetCycle(id)
}

func (s *Store) GetCycle(id string) (*protocol.AutopilotCycle, error) {
	return queryOne(s.db, scanCycle, `SELECT `+cycleCols+` FROM autopilot_cycles WHERE id=?`, id)
}

func (s *Store) RenewCycles(workerID string, ids []string, leaseFor time.Duration) error {
	if len(ids) == 0 {
		return nil
	}
	args := []any{s.Now().Add(leaseFor).UnixMilli(), workerID}
	_, err := s.db.Exec(`UPDATE autopilot_cycles SET lease_until=? WHERE worker_id=? AND status=`+lit(protocol.CycleRunning)+`
		AND id IN (`+placeholders(ids, &args)+`)`, args...)
	return err
}

func (s *Store) ExpireCycles() ([]string, error) {
	now := s.Now().UnixMilli()
	return queryAll(s.db, scanString, expireCycleSQL+` RETURNING project`, now, now)
}

func (s *Store) FailCycle(id, workerID, summary, errMsg string, findings []protocol.AutopilotFinding, cost float64) error {
	res, err := s.db.Exec(`UPDATE autopilot_cycles SET status=?, summary=?, error=?, findings_json=?, cost_usd=?, finished_at=?, lease_until=0
		WHERE id=? AND worker_id=? AND status=`+lit(protocol.CycleRunning),
		protocol.CycleFailed, summary, errMsg, jsonCol(textutil.NonNil(findings)), cost, s.Now().UnixMilli(), id, workerID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

type CycleTx struct {
	s  *Store
	tx *sql.Tx
	ID string
}

func (c *CycleTx) GetAutopilotState(project string) (*AutopilotState, error) {
	return getAutopilotState(c.tx, project)
}

func (c *CycleTx) AutopilotActive(project string) (int, error) { return autopilotActive(c.tx, project) }

func (c *CycleTx) AutopilotCreatedSince(project string, t time.Time) (int, error) {
	return autopilotCreatedSince(c.tx, project, t)
}

func (c *CycleTx) ProjectCostSince(project string, t time.Time) (float64, error) {
	return projectCostSince(c.tx, project, t)
}

func (c *CycleTx) FindingDuplicate(project, fingerprint, titleNorm string, since time.Time) (bool, error) {
	return findingDuplicate(c.tx, project, fingerprint, titleNorm, since)
}

func (c *CycleTx) CreateIngest(project, title, briefing string, labels []string, repo string) (string, error) {
	return c.s.insertIngest(c.tx, NewIngest{Project: project, Title: title, Briefing: briefing, Labels: labels, Source: protocol.SourceAutopilot, Repo: repo})
}

func (c *CycleTx) AddFinding(project, fingerprint, title, titleNorm, ingestID string) error {
	_, err := c.tx.Exec(`INSERT OR REPLACE INTO autopilot_findings (project, fingerprint, title, title_norm, cycle_id, ingest_id, created_at)
		VALUES (?,?,?,?,?,?,?)`, project, fingerprint, title, titleNorm, c.ID, ingestID, c.s.Now().UnixMilli())
	return err
}

func (s *Store) CompleteCycle(id, workerID string, cost float64,
	fn func(tx *CycleTx) (summary string, findings []protocol.AutopilotFinding, err error)) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE autopilot_cycles SET lease_until=0
		WHERE id=? AND worker_id=? AND status=`+lit(protocol.CycleRunning)+` AND lease_until >= ?`, id, workerID, s.Now().UnixMilli())
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	summary, findings, err := fn(&CycleTx{s: s, tx: tx, ID: id})
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE autopilot_cycles SET status=?, summary=?, error='', findings_json=?, cost_usd=?, finished_at=?, lease_until=0
		WHERE id=?`, protocol.CycleDone, summary, jsonCol(textutil.NonNil(findings)), cost, s.Now().UnixMilli(), id); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) RecordSkip(project, reason, detail string) error {
	now := s.Now().UnixMilli()
	var id, status, prev string
	err := s.db.QueryRow(`SELECT id, status, reason FROM autopilot_cycles WHERE project=? ORDER BY started_at DESC, rowid DESC LIMIT 1`, project).
		Scan(&id, &status, &prev)
	if err == nil && status == protocol.CycleSkipped && prev == reason {
		_, err = s.db.Exec(`UPDATE autopilot_cycles SET finished_at=?, summary=? WHERE id=?`, now, detail, id)
		return err
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO autopilot_cycles (id, project, status, reason, started_at, finished_at, summary) VALUES (?,?,?,?,?,?,?)`,
		newID(), project, protocol.CycleSkipped, reason, now, now, detail)
	return err
}

func (s *Store) RunningCycle(project string) (*protocol.AutopilotCycle, error) {
	return s.cycleOrNil(`SELECT `+cycleCols+` FROM autopilot_cycles WHERE project=? AND status=`+lit(protocol.CycleRunning), project)
}

var cycleFinished = in("status", protocol.CycleDone, protocol.CycleFailed)

func (s *Store) LastFinishedCycle(project string) (*protocol.AutopilotCycle, error) {
	return s.cycleOrNil(`SELECT `+cycleCols+` FROM autopilot_cycles WHERE project=? AND `+cycleFinished+`
		ORDER BY started_at DESC, rowid DESC LIMIT 1`, project)
}

func (s *Store) cycleOrNil(q string, args ...any) (*protocol.AutopilotCycle, error) {
	c, err := queryOne(s.db, scanCycle, q, args...)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return c, err
}

func (s *Store) FailedStreak(project string, n int) (bool, error) {
	statuses, err := queryAll(s.db, scanString, `SELECT status FROM autopilot_cycles WHERE project=? AND `+cycleFinished+`
		AND started_at >= COALESCE((SELECT resumed_at FROM autopilot_state WHERE project=?), 0)
		ORDER BY started_at DESC, rowid DESC LIMIT ?`, project, project, n)
	if err != nil {
		return false, err
	}
	for _, st := range statuses {
		if st != protocol.CycleFailed {
			return false, nil
		}
	}
	return len(statuses) == n, nil
}

func (s *Store) ListCycles(project string, limit int) ([]*protocol.AutopilotCycle, error) {
	if limit <= 0 {
		limit = 20
	}
	out, err := queryAll(s.db, scanCycle, `SELECT `+cycleCols+` FROM autopilot_cycles WHERE project=? ORDER BY started_at DESC, rowid DESC LIMIT ?`, project, limit)
	if err != nil {
		return nil, err
	}
	for _, c := range out {
		if c.Tasks, err = s.CycleTasks(c.ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) CycleTasks(cycleID string) ([]protocol.AutopilotTask, error) {
	return queryAll(s.db, func(sc scanner) (protocol.AutopilotTask, error) {
		var t protocol.AutopilotTask
		return t, sc.Scan(&t.Title, &t.IngestID, &t.Ingest, &t.TaskKey, &t.TaskURL, &t.RunID, &t.RunStatus)
	}, `SELECT f.title, f.ingest_id, COALESCE(i.status,''), COALESCE(i.task_key,''), COALESCE(i.task_url,''),
		COALESCE(i.run_id,''), COALESCE(r.status,'')
		FROM autopilot_findings f LEFT JOIN ingests i ON i.id=f.ingest_id LEFT JOIN runs r ON r.id=i.run_id AND i.run_id<>''
		WHERE f.cycle_id=? ORDER BY f.created_at`, cycleID)
}

var openIngestStatuses = []string{protocol.IngestPending, protocol.IngestProcessing}

var openTask = `(` + in("i.status", openIngestStatuses...) +
	` OR (i.status=` + lit(protocol.IngestDone) + ` AND ` + in("r.status", model.ActiveStatuses...) + `))`

func (s *Store) CycleOpenTasks(cycleID string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM autopilot_findings f JOIN ingests i ON i.id=f.ingest_id
		LEFT JOIN runs r ON r.id=i.run_id AND i.run_id<>'' WHERE f.cycle_id=? AND `+openTask, cycleID).Scan(&n)
	return n, err
}

func (s *Store) AutopilotActive(project string) (int, error) {
	return autopilotActive(s.db, project)
}

func autopilotActive(db queryer, project string) (int, error) {
	var n int
	err := db.QueryRow(`SELECT
		(SELECT COUNT(*) FROM ingests WHERE project=? AND source=? AND `+in("status", openIngestStatuses...)+`) +
		(SELECT COUNT(*) FROM runs WHERE project=? AND source=? AND `+in("status", model.ActiveStatuses...)+`)`,
		project, protocol.SourceAutopilot, project, protocol.SourceAutopilot).Scan(&n)
	return n, err
}

func (s *Store) AutopilotCreatedSince(project string, t time.Time) (int, error) {
	return autopilotCreatedSince(s.db, project, t)
}

func autopilotCreatedSince(db queryer, project string, t time.Time) (int, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM ingests WHERE project=? AND source=? AND created_at >= ?`,
		project, protocol.SourceAutopilot, t.UnixMilli()).Scan(&n)
	return n, err
}

var findingsRecent = `FROM autopilot_findings f LEFT JOIN ingests i ON i.id=f.ingest_id
	LEFT JOIN runs r ON r.id=i.run_id AND i.run_id<>''
	WHERE f.project=? AND (f.created_at >= ? OR ` + openTask + `)`

func findingDuplicate(db queryer, project, fingerprint, titleNorm string, since time.Time) (bool, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) `+findingsRecent+` AND (f.fingerprint=? OR f.title_norm=?)`,
		project, since.UnixMilli(), fingerprint, titleNorm).Scan(&n)
	return n > 0, err
}

func (s *Store) RecentFindings(project string, since time.Time, limit int) ([]string, error) {
	return queryAll(s.db, func(sc scanner) (string, error) {
		var title, fp, key, st string
		if err := sc.Scan(&title, &fp, &key, &st); err != nil {
			return "", err
		}
		line := title + " [" + fp
		if key != "" {
			line += ", " + key
		}
		if st != "" {
			line += ", " + st
		}
		return line + "]", nil
	}, `SELECT f.title, f.fingerprint, COALESCE(i.task_key,''), COALESCE(r.status, i.status, '') `+findingsRecent+`
		ORDER BY f.created_at DESC LIMIT ?`, project, since.UnixMilli(), limit)
}

func (s *Store) ProjectCostSince(project string, t time.Time) (float64, error) {
	return projectCostSince(s.db, project, t)
}

func projectCostSince(db queryer, project string, t time.Time) (float64, error) {
	var c float64
	err := db.QueryRow(`SELECT COALESCE(SUM(cost_usd), 0) FROM (`+costRows+`) WHERE project=? AND at >= ?`,
		project, t.UnixMilli()).Scan(&c)
	return c, err
}
