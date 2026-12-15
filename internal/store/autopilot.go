package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

const autopilotSchema = `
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
CREATE UNIQUE INDEX IF NOT EXISTS autopilot_one_running ON autopilot_cycles(project) WHERE status='running';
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
	Overrides    config.LimitOverrides
	Usage        *model.Usage
}

func (s *Store) ensureState(project string) error {
	_, err := s.db.Exec(`INSERT OR IGNORE INTO autopilot_state (project) VALUES (?)`, project)
	return err
}

func (s *Store) GetAutopilotState(project string) (*AutopilotState, error) {
	return getAutopilotState(s.db, project)
}

func getAutopilotState(db queryer, project string) (*AutopilotState, error) {
	st := &AutopilotState{}
	var paused, runNow int
	var ov, usage string
	err := db.QueryRow(`SELECT paused, paused_reason, run_now, overrides_json, usage_json FROM autopilot_state WHERE project=?`, project).
		Scan(&paused, &st.PausedReason, &runNow, &ov, &usage)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	st.Paused, st.RunNow = paused == 1, runNow == 1
	json.Unmarshal([]byte(ov), &st.Overrides)
	if usage != "" {
		var u model.Usage
		if json.Unmarshal([]byte(usage), &u) == nil {
			st.Usage = &u
		}
	}
	return st, nil
}

func (s *Store) SetAutopilotPaused(project string, paused bool, reason string) error {
	if err := s.ensureState(project); err != nil {
		return err
	}
	if paused {
		_, err := s.db.Exec(`UPDATE autopilot_state SET paused=1, paused_reason=? WHERE project=?`, reason, project)
		return err
	}
	_, err := s.db.Exec(`UPDATE autopilot_state SET paused=0, paused_reason='', resumed_at=? WHERE project=?`, time.Now().UnixMilli(), project)
	return err
}

func (s *Store) SetAutopilotRunNow(project string, v bool) error {
	if err := s.ensureState(project); err != nil {
		return err
	}
	_, err := s.db.Exec(`UPDATE autopilot_state SET run_now=? WHERE project=?`, v, project)
	return err
}

func (s *Store) SetAutopilotOverrides(project string, o config.LimitOverrides) error {
	if err := s.ensureState(project); err != nil {
		return err
	}
	b, _ := json.Marshal(o)
	_, err := s.db.Exec(`UPDATE autopilot_state SET overrides_json=? WHERE project=?`, string(b), project)
	return err
}

func (s *Store) SetUsage(project string, u *model.Usage) error {
	if u == nil || u.At.IsZero() {
		return nil
	}
	if err := s.ensureState(project); err != nil {
		return err
	}
	if st, err := s.GetAutopilotState(project); err == nil && st.Usage != nil && st.Usage.At.Before(u.At) {
		u = model.MergeUsage(st.Usage, u, u.At)
	}
	b, _ := json.Marshal(u)
	_, err := s.db.Exec(`UPDATE autopilot_state SET usage_json=?, usage_at=? WHERE project=? AND usage_at < ?`,
		string(b), u.At.UnixMilli(), project, u.At.UnixMilli())
	return err
}

const cycleCols = `id, project, status, reason, worker_id, started_at, finished_at, summary, error, findings_json, cost_usd, lease_until`

func scanCycle(sc interface{ Scan(...any) error }) (*protocol.AutopilotCycle, error) {
	var c protocol.AutopilotCycle
	var st, fin, lease int64
	var findings string
	err := sc.Scan(&c.ID, &c.Project, &c.Status, &c.Reason, &c.WorkerID, &st, &fin, &c.Summary, &c.Error, &findings, &c.CostUSD, &lease)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	json.Unmarshal([]byte(findings), &c.Findings)
	c.StartedAt = time.UnixMilli(st).UTC()
	if fin > 0 {
		c.FinishedAt = time.UnixMilli(fin).UTC()
	}
	if lease > 0 {
		c.LeaseUntil = time.UnixMilli(lease).UTC()
	}
	return &c, nil
}

func (s *Store) ClaimCycle(project, workerID string, leaseFor time.Duration) (*protocol.AutopilotCycle, error) {
	ms := time.Now().UnixMilli()
	if _, err := s.db.Exec(`UPDATE autopilot_cycles SET status='failed', error='worker lease expired', finished_at=?, lease_until=0
		WHERE project=? AND status='running' AND lease_until < ?`, ms, project, ms); err != nil {
		return nil, err
	}
	id := newID()
	now := time.Now()
	_, err := s.db.Exec(`INSERT INTO autopilot_cycles (id, project, status, worker_id, started_at, lease_until) VALUES (?,?,?,?,?,?)`,
		id, project, protocol.CycleRunning, workerID, now.UnixMilli(), now.Add(leaseFor).UnixMilli())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, nil
		}
		return nil, err
	}
	return s.GetCycle(id)
}

func (s *Store) GetCycle(id string) (*protocol.AutopilotCycle, error) {
	return scanCycle(s.db.QueryRow(`SELECT `+cycleCols+` FROM autopilot_cycles WHERE id=?`, id))
}

func (s *Store) RenewCycles(workerID string, ids []string, leaseFor time.Duration) error {
	if len(ids) == 0 {
		return nil
	}
	args := []any{time.Now().Add(leaseFor).UnixMilli(), workerID}
	_, err := s.db.Exec(`UPDATE autopilot_cycles SET lease_until=? WHERE worker_id=? AND status='running' AND id IN (`+placeholders(ids, &args)+`)`, args...)
	return err
}

func (s *Store) ExpireCycles() ([]string, error) {
	now := time.Now().UnixMilli()
	rows, err := s.db.Query(`UPDATE autopilot_cycles SET status='failed', error='worker lease expired', finished_at=?, lease_until=0
		WHERE status='running' AND lease_until < ? RETURNING project`, now, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) FinishCycle(id, workerID, status, summary, errMsg string, findings []protocol.AutopilotFinding, cost float64) error {
	if findings == nil {
		findings = []protocol.AutopilotFinding{}
	}
	f, _ := json.Marshal(findings)
	res, err := s.db.Exec(`UPDATE autopilot_cycles SET status=?, summary=?, error=?, findings_json=?, cost_usd=?, finished_at=?, lease_until=0
		WHERE id=? AND worker_id=? AND status='running'`, status, summary, errMsg, string(f), cost, time.Now().UnixMilli(), id, workerID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

type CycleTx struct {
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

func (c *CycleTx) CreateIngest(project, title, briefing string, labels []string, source, repo string) (string, error) {
	return insertIngest(c.tx, project, title, briefing, labels, source, repo)
}

func (c *CycleTx) AddFinding(project, fingerprint, title, titleNorm, ingestID string) error {
	return addFinding(c.tx, project, fingerprint, title, titleNorm, c.ID, ingestID)
}

func (s *Store) CompleteCycle(id, workerID string, cost float64,
	fn func(tx *CycleTx) (summary string, findings []protocol.AutopilotFinding, err error)) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE autopilot_cycles SET lease_until=0
		WHERE id=? AND worker_id=? AND status='running' AND lease_until >= ?`, id, workerID, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	summary, findings, err := fn(&CycleTx{tx: tx, ID: id})
	if err != nil {
		return err
	}
	if findings == nil {
		findings = []protocol.AutopilotFinding{}
	}
	f, _ := json.Marshal(findings)
	if _, err := tx.Exec(`UPDATE autopilot_cycles SET status=?, summary=?, error='', findings_json=?, cost_usd=?, finished_at=?, lease_until=0
		WHERE id=?`, protocol.CycleDone, summary, string(f), cost, time.Now().UnixMilli(), id); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) RecordSkip(project, reason, detail string) error {
	now := time.Now().UnixMilli()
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
	c, err := scanCycle(s.db.QueryRow(`SELECT `+cycleCols+` FROM autopilot_cycles WHERE project=? AND status='running'`, project))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return c, err
}

func (s *Store) LastFinishedCycle(project string) (*protocol.AutopilotCycle, error) {
	c, err := scanCycle(s.db.QueryRow(`SELECT `+cycleCols+` FROM autopilot_cycles WHERE project=? AND status IN ('done','failed')
		ORDER BY started_at DESC, rowid DESC LIMIT 1`, project))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return c, err
}

func (s *Store) FailedStreak(project string, n int) (bool, error) {
	rows, err := s.db.Query(`SELECT status FROM autopilot_cycles WHERE project=? AND status IN ('done','failed')
		AND started_at >= COALESCE((SELECT resumed_at FROM autopilot_state WHERE project=?), 0)
		ORDER BY started_at DESC, rowid DESC LIMIT ?`, project, project, n)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var st string
		rows.Scan(&st)
		if st != protocol.CycleFailed {
			return false, nil
		}
		count++
	}
	return count == n, rows.Err()
}

func (s *Store) ListCycles(project string, limit int) ([]*protocol.AutopilotCycle, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.Query(`SELECT `+cycleCols+` FROM autopilot_cycles WHERE project=? ORDER BY started_at DESC, rowid DESC LIMIT ?`, project, limit)
	if err != nil {
		return nil, err
	}
	var out []*protocol.AutopilotCycle
	for rows.Next() {
		c, err := scanCycle(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, c)
	}
	rows.Close()
	for _, c := range out {
		if c.Tasks, err = s.CycleTasks(c.ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) CycleTasks(cycleID string) ([]protocol.AutopilotTask, error) {
	rows, err := s.db.Query(`SELECT f.title, f.ingest_id, COALESCE(i.status,''), COALESCE(i.task_key,''), COALESCE(i.task_url,''),
		COALESCE(i.run_id,''), COALESCE(r.status,'')
		FROM autopilot_findings f LEFT JOIN ingests i ON i.id=f.ingest_id LEFT JOIN runs r ON r.id=i.run_id AND i.run_id<>''
		WHERE f.cycle_id=? ORDER BY f.created_at`, cycleID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []protocol.AutopilotTask
	for rows.Next() {
		var t protocol.AutopilotTask
		if err := rows.Scan(&t.Title, &t.IngestID, &t.Ingest, &t.TaskKey, &t.TaskURL, &t.RunID, &t.RunStatus); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

const openTask = `(i.status IN ('pending','processing') OR (i.status='done' AND r.status IN ('pending','queued','running')))`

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
		(SELECT COUNT(*) FROM ingests WHERE project=? AND source='autopilot' AND status IN ('pending','processing')) +
		(SELECT COUNT(*) FROM runs WHERE project=? AND source='autopilot' AND status IN ('pending','queued','running'))`,
		project, project).Scan(&n)
	return n, err
}

func (s *Store) AutopilotCreatedSince(project string, t time.Time) (int, error) {
	return autopilotCreatedSince(s.db, project, t)
}

func autopilotCreatedSince(db queryer, project string, t time.Time) (int, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM ingests WHERE project=? AND source='autopilot' AND created_at >= ?`, project, t.UnixMilli()).Scan(&n)
	return n, err
}

const findingsRecent = `FROM autopilot_findings f LEFT JOIN ingests i ON i.id=f.ingest_id
	LEFT JOIN runs r ON r.id=i.run_id AND i.run_id<>''
	WHERE f.project=? AND (f.created_at >= ? OR ` + openTask + `)`

func (s *Store) FindingDuplicate(project, fingerprint, titleNorm string, since time.Time) (bool, error) {
	return findingDuplicate(s.db, project, fingerprint, titleNorm, since)
}

func findingDuplicate(db queryer, project, fingerprint, titleNorm string, since time.Time) (bool, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) `+findingsRecent+` AND (f.fingerprint=? OR f.title_norm=?)`,
		project, since.UnixMilli(), fingerprint, titleNorm).Scan(&n)
	return n > 0, err
}

func (s *Store) RecentFindings(project string, since time.Time, limit int) ([]string, error) {
	rows, err := s.db.Query(`SELECT f.title, f.fingerprint, COALESCE(i.task_key,''), COALESCE(r.status, i.status, '') `+findingsRecent+`
		ORDER BY f.created_at DESC LIMIT ?`, project, since.UnixMilli(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var title, fp, key, st string
		if err := rows.Scan(&title, &fp, &key, &st); err != nil {
			return nil, err
		}
		line := title + " [" + fp
		if key != "" {
			line += ", " + key
		}
		if st != "" {
			line += ", " + st
		}
		out = append(out, line+"]")
	}
	return out, rows.Err()
}

func (s *Store) AddFinding(project, fingerprint, title, titleNorm, cycleID, ingestID string) error {
	return addFinding(s.db, project, fingerprint, title, titleNorm, cycleID, ingestID)
}

func addFinding(db execer, project, fingerprint, title, titleNorm, cycleID, ingestID string) error {
	_, err := db.Exec(`INSERT OR REPLACE INTO autopilot_findings (project, fingerprint, title, title_norm, cycle_id, ingest_id, status, created_at)
		VALUES (?,?,?,?,?,?,'created',?)`, project, fingerprint, title, titleNorm, cycleID, ingestID, time.Now().UnixMilli())
	return err
}

func (s *Store) LinkFinding(ingestID, taskKey, runID string) error {
	_, err := s.db.Exec(`UPDATE autopilot_findings SET task_key=?, run_id=? WHERE ingest_id=?`, taskKey, runID, ingestID)
	return err
}

func (s *Store) SetRunSource(id, source string) error {
	_, err := s.execChange(ChangeRun, id, `UPDATE runs SET source=? WHERE id=?`, source, id)
	return err
}

func (s *Store) ProjectCostSince(project string, t time.Time) (float64, error) {
	return projectCostSince(s.db, project, t)
}

func projectCostSince(db queryer, project string, t time.Time) (float64, error) {
	var c float64
	err := db.QueryRow(`SELECT
		COALESCE((SELECT SUM(cost_usd) FROM runs WHERE project=? AND updated_at >= ?), 0) +
		COALESCE((SELECT SUM(cost_usd) FROM autopilot_cycles WHERE project=? AND started_at >= ?), 0)`,
		project, t.UnixMilli(), project, t.UnixMilli()).Scan(&c)
	return c, err
}
