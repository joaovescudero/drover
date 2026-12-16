package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/attachments"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"

	_ "modernc.org/sqlite"
)

var ErrNotFound = errors.New("not found")

var ErrConflict = errors.New("conflict")

var ErrActiveRun = errors.New("an active run for this task already exists")

type Store struct {
	db       *sql.DB
	OnChange func()
	Now      func() time.Time
}

var activeRunIndex = `CREATE UNIQUE INDEX IF NOT EXISTS runs_active_task ON runs(project, task_key)
  WHERE ` + in("status", model.ActiveStatuses...) + `;`

var schema = `
CREATE TABLE IF NOT EXISTS runs (
  id TEXT PRIMARY KEY,
  project TEXT NOT NULL,
  task_key TEXT NOT NULL,
  task_title TEXT NOT NULL DEFAULT '',
  task_url TEXT NOT NULL DEFAULT '',
  repo TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL,
  current_step TEXT NOT NULL DEFAULT '',
  waiting_for TEXT NOT NULL DEFAULT '',
  message TEXT NOT NULL DEFAULT '',
  worker_id TEXT NOT NULL DEFAULT '',
  branch TEXT NOT NULL DEFAULT '',
  pr_url TEXT NOT NULL DEFAULT '',
  cost_usd REAL NOT NULL DEFAULT 0,
  state TEXT NOT NULL DEFAULT '',
  start_step TEXT NOT NULL DEFAULT '',
  task_json TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  lease_until INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS runs_project_status ON runs(project, status);
` + activeRunIndex + `
CREATE TABLE IF NOT EXISTS events (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  run_id TEXT NOT NULL,
  ts INTEGER NOT NULL,
  step TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL,
  message TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS events_run ON events(run_id, id);
CREATE TABLE IF NOT EXISTS decisions (
  run_id TEXT NOT NULL,
  key TEXT NOT NULL,
  approved INTEGER NOT NULL,
  comment TEXT NOT NULL DEFAULT '',
  at INTEGER NOT NULL,
  PRIMARY KEY (run_id, key)
);
CREATE TABLE IF NOT EXISTS cancels (run_id TEXT PRIMARY KEY);
CREATE TABLE IF NOT EXISTS ingests (
  id TEXT PRIMARY KEY,
  project TEXT NOT NULL,
  title TEXT NOT NULL DEFAULT '',
  briefing TEXT NOT NULL,
  labels TEXT NOT NULL DEFAULT '[]',
  status TEXT NOT NULL,           -- pending | processing | done | failed | run_failed
  worker_id TEXT NOT NULL DEFAULT '',
  task_key TEXT NOT NULL DEFAULT '',
  task_url TEXT NOT NULL DEFAULT '',
  run_id TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS ingests_project ON ingests(project, status);
CREATE TABLE IF NOT EXISTS seen_tasks (
  project TEXT NOT NULL,
  task_key TEXT NOT NULL,
  first_seen INTEGER NOT NULL,
  PRIMARY KEY (project, task_key)
);
CREATE TABLE IF NOT EXISTS attachments (
  id TEXT PRIMARY KEY,
  project TEXT NOT NULL,
  name TEXT,
  mime TEXT NOT NULL,
  size INTEGER NOT NULL,
  sha256 TEXT,
  data BLOB NOT NULL,
  created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS attachments_project ON attachments(project);
CREATE TABLE IF NOT EXISTS error_reports (
  fingerprint TEXT PRIMARY KEY,
  kind TEXT NOT NULL,
  first_seen INTEGER NOT NULL,
  last_seen INTEGER NOT NULL,
  reported_at INTEGER NOT NULL,   -- when ingest_id was created (dedup window + daily limit)
  count INTEGER NOT NULL DEFAULT 0,
  last_run_id TEXT NOT NULL DEFAULT '',
  projects TEXT NOT NULL DEFAULT '[]',
  ingest_id TEXT NOT NULL DEFAULT '',
  task_key TEXT NOT NULL DEFAULT '',
  task_url TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS error_reports_ingest ON error_reports(ingest_id);
CREATE TABLE IF NOT EXISTS worker_settings (
  id TEXT PRIMARY KEY,
  data TEXT NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS project_settings (
  id TEXT PRIMARY KEY,
  data TEXT NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS workers (
  id TEXT PRIMARY KEY,
  hostname TEXT NOT NULL,
  projects TEXT NOT NULL,
  active_runs TEXT NOT NULL,
  capacity INTEGER NOT NULL,
  version TEXT NOT NULL,
  last_seen INTEGER NOT NULL
);
`

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	for _, c := range []struct{ table, col, def string }{
		{"decisions", "answers", "TEXT NOT NULL DEFAULT '[]'"},
		{"decisions", "changes", "INTEGER NOT NULL DEFAULT 0"},
		{"runs", "failure_kind", "TEXT NOT NULL DEFAULT ''"},
		{"runs", "error_step", "TEXT NOT NULL DEFAULT ''"},
		{"runs", "error_step_type", "TEXT NOT NULL DEFAULT ''"},
		{"ingests", "source", "TEXT NOT NULL DEFAULT '" + protocol.SourceInbox + "'"},
		{"workers", "stats", "TEXT NOT NULL DEFAULT ''"},
		{"workers", "config", "TEXT NOT NULL DEFAULT ''"},
		{"ingests", "repo", "TEXT NOT NULL DEFAULT ''"},
		{"ingests", "title_auto", "INTEGER NOT NULL DEFAULT 0"},
		{"runs", "source", "TEXT NOT NULL DEFAULT ''"},
		{"ingests", "task_json", "TEXT NOT NULL DEFAULT ''"},
		{"runs", "closed_at", "INTEGER NOT NULL DEFAULT 0"},
		{"runs", "close_status", "TEXT NOT NULL DEFAULT ''"},
		{"runs", "close_comment", "TEXT NOT NULL DEFAULT ''"},
		{"runs", "close_pr", "INTEGER NOT NULL DEFAULT 0"},
		{"runs", "close_error", "TEXT NOT NULL DEFAULT ''"},
		{"runs", "close_lease_until", "INTEGER NOT NULL DEFAULT 0"},
		{"runs", "close_worker", "TEXT NOT NULL DEFAULT ''"},
		{"runs", "close_done", "TEXT NOT NULL DEFAULT ''"},
		{"runs", "requires_os", "TEXT NOT NULL DEFAULT ''"},
		{"workers", "os", "TEXT NOT NULL DEFAULT ''"},
		{"workers", "arch", "TEXT NOT NULL DEFAULT ''"},
		{"workers", "binary_sha", "TEXT NOT NULL DEFAULT ''"},
		{"workers", "update_status", "TEXT NOT NULL DEFAULT ''"},
		{"workers", "update_force", "INTEGER NOT NULL DEFAULT 0"},
	} {
		if err := addColumn(db, c.table, c.col, c.def); err != nil {
			return nil, fmt.Errorf("migrate %s.%s: %w", c.table, c.col, err)
		}
	}
	for _, m := range []struct{ name, ddl string }{
		{"autopilot", autopilotSchema},
		{"usage", usageSchema},
		{"queues", queueSchema},
		{"pings", pingSchema},
		{"changes", changesSchema},
		{"devices", deviceSchema},
	} {
		if _, err := db.Exec(m.ddl); err != nil {
			return nil, fmt.Errorf("migrate %s: %w", m.name, err)
		}
	}
	st := &Store{db: db, Now: time.Now}
	if err := st.migrateLimitOverrides(); err != nil {
		return nil, fmt.Errorf("migrate autopilot limit overrides: %w", err)
	}
	return st, nil
}

func addColumn(db *sql.DB, table, col, def string) error {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		if name == col {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	_, err = db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + col + ` ` + def)
	return err
}

func (s *Store) Close() error { return s.db.Close() }

func newID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return time.Now().UTC().Format("060102") + "-" + hex.EncodeToString(b)
}

func internalKey(id string) string {
	if i := strings.LastIndex(id, "-"); i >= 0 && len(id)-i > 7 {
		id = id[i+1 : i+7]
	}
	return model.InternalKeyPrefix + strings.ToUpper(id)
}

const (
	runColsBefore = `id, project, task_key, task_title, task_url, repo, status, current_step, waiting_for, message,
 worker_id, branch, pr_url, cost_usd, `
	runColsAfter = `, start_step, created_at, updated_at, lease_until, failure_kind, source,
 closed_at, close_status, close_comment, close_error, requires_os`
	runCols     = runColsBefore + `state` + runColsAfter
	runListCols = runColsBefore + `''` + runColsAfter
)

func scanRun(sc scanner) (*protocol.Run, error) {
	var r protocol.Run
	var state string
	var c, u, l, closed int64
	err := sc.Scan(&r.ID, &r.Project, &r.TaskKey, &r.TaskTitle, &r.TaskURL, &r.Repo, &r.Status, &r.CurrentStep,
		&r.WaitingFor, &r.Message, &r.WorkerID, &r.Branch, &r.PRURL, &r.CostUSD, &state, &r.StartStep, &c, &u, &l, &r.FailureKind, &r.Source,
		&closed, &r.CloseStatus, &r.CloseComment, &r.CloseError, &r.RequiresOS)
	if err != nil {
		return nil, err
	}
	if state != "" {
		r.State = json.RawMessage(state)
	}
	r.CreatedAt, r.UpdatedAt = time.UnixMilli(c).UTC(), time.UnixMilli(u).UTC()
	if l > 0 {
		r.LeaseUntil = time.UnixMilli(l).UTC()
	}
	if closed > 0 {
		t := time.UnixMilli(closed).UTC()
		r.ClosedAt = &t
	}
	return &r, nil
}

type NewRun struct {
	Project string
	Task    model.Task
	Repo    string
	Status  string
	Source  string
}

func (s *Store) CreateRun(n NewRun) (*protocol.Run, error) {
	run, err := s.createRun(n, false)
	return run, err
}

func (s *Store) CreateRunIfUnseen(n NewRun) (*protocol.Run, error) {
	run, err := s.createRun(n, true)
	if errors.Is(err, ErrActiveRun) {
		return nil, nil
	}
	return run, err
}

func (s *Store) createRun(n NewRun, unseenOnly bool) (*protocol.Run, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	id, err := s.insertRun(tx, n, unseenOnly)
	if errors.Is(err, ErrActiveRun) {
		if err := s.commit(tx); err != nil {
			return nil, err
		}
		return nil, ErrActiveRun
	}
	if err != nil || id == "" {
		return nil, err
	}
	if err := s.commit(tx); err != nil {
		return nil, err
	}
	return s.GetRun(id)
}

func (s *Store) insertRun(db execer, n NewRun, unseenOnly bool) (string, error) {
	first, err := s.markSeen(db, n.Project, n.Task.Key)
	if err != nil || (unseenOnly && !first) {
		return "", err
	}
	now := s.Now().UnixMilli()
	id := newID()
	status, requiresOS, failureKind, message := n.Status, "", "", ""
	if goos, err := model.RequiredOS(n.Task.Labels); err != nil {
		status, failureKind, message = model.StatusFailed, protocol.FailureTask, err.Error()
	} else {
		requiresOS = goos
	}
	_, err = db.Exec(`INSERT INTO runs (id, project, task_key, task_title, task_url, repo, status, task_json, created_at, updated_at,
		requires_os, failure_kind, message, source)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, n.Project, n.Task.Key, n.Task.Title, n.Task.URL, n.Repo, status, jsonCol(n.Task), now, now,
		requiresOS, failureKind, message, n.Source)
	if err != nil {
		return "", activeRunErr(err)
	}
	if err := s.recordChange(db, ChangeRun, id); err != nil {
		return "", err
	}
	if message != "" {
		if err := s.insertEvent(db, id, protocol.Event{Kind: protocol.EventError, Message: message}); err != nil {
			return "", err
		}
	}
	return id, nil
}

func activeRunErr(err error) error {
	if isUnique(err) {
		return ErrActiveRun
	}
	return err
}

func (s *Store) markSeen(db execer, project, taskKey string) (bool, error) {
	res, err := db.Exec(`INSERT OR IGNORE INTO seen_tasks (project, task_key, first_seen) VALUES (?,?,?)`,
		project, taskKey, s.Now().UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *Store) RunTask(runID string) (model.Task, error) {
	return queryOne(s.db, func(sc scanner) (model.Task, error) {
		var t model.Task
		return t, sc.Scan(jsonCol(&t))
	}, `SELECT task_json FROM runs WHERE id=?`, runID)
}

func (s *Store) GetRun(id string) (*protocol.Run, error) {
	return getRun(s.db, id)
}

func getRun(db queryer, id string) (*protocol.Run, error) {
	return queryOne(db, scanRun, `SELECT `+runCols+` FROM runs WHERE id=?`, id)
}

func (s *Store) RunSummary(id string) (*protocol.Run, error) {
	return queryOne(s.db, scanRun, `SELECT `+runListCols+` FROM runs WHERE id=?`, id)
}

func (s *Store) ListRuns(project, status, source string, limit int) ([]*protocol.Run, error) {
	q := `SELECT ` + runListCols + ` FROM runs WHERE 1=1`
	var args []any
	if project != "" {
		q += ` AND project=?`
		args = append(args, project)
	}
	q += sourceFilter(source, &args)
	if status != "" {
		q += ` AND status IN (` + placeholders(strings.Split(status, ","), &args) + `)`
	}
	if limit <= 0 {
		limit = 200
	}
	return queryAll(s.db, scanRun, q+` ORDER BY updated_at DESC LIMIT ?`, append(args, limit)...)
}

func (s *Store) ListOpenFailedRuns(project, source string) ([]*protocol.Run, error) {
	q := `SELECT ` + runListCols + ` FROM runs WHERE status=? AND closed_at=0`
	args := []any{model.StatusFailed}
	if project != "" {
		q += ` AND project=?`
		args = append(args, project)
	}
	q += sourceFilter(source, &args)
	return queryAll(s.db, scanRun, q+` ORDER BY updated_at`, args...)
}

func sourceFilter(source string, args *[]any) string {
	switch source {
	case "":
		return ""
	case protocol.SourceManual:
		return ` AND source=''`
	}
	*args = append(*args, source)
	return ` AND source=?`
}

type Yield struct {
	Projects   map[string]map[string]bool
	Grace      time.Duration
	Executing  map[string]bool
	Unassigned map[string][]string
}

func (y Yield) yields(r *protocol.Run) bool {
	peers := y.Projects[r.Project]
	if len(peers) == 0 {
		return false
	}
	return r.RequiresOS == "" || peers[r.RequiresOS]
}

func (s *Store) Lease(workerID, workerOS string, projects []string, leaseFor, stickyFor time.Duration, maxPerProject map[string]int, y Yield) (*protocol.Run, error) {
	if len(projects) == 0 {
		return nil, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := s.Now()
	var args []any
	q := `SELECT ` + runCols + ` FROM runs WHERE status=` + lit(model.StatusQueued) + ` AND project IN (` + placeholders(projects, &args) + `)
	  AND (worker_id='' OR worker_id=? OR worker_id NOT IN (SELECT id FROM workers WHERE last_seen > ?)`
	args = append(args, workerID, now.Add(-stickyFor).UnixMilli())
	for _, p := range projects {
		if ids := y.Unassigned[p]; len(ids) > 0 {
			args = append(args, p)
			q += ` OR (project=? AND worker_id IN (` + placeholders(ids, &args) + `))`
		}
	}
	q += `)`
	if workerOS != "" {
		q += ` AND (requires_os='' OR requires_os=?)`
		args = append(args, workerOS)
	} else {
		q += ` AND requires_os=''`
	}
	q += ` ORDER BY (worker_id=?) DESC, created_at ASC LIMIT 20`
	args = append(args, workerID)
	cands, err := queryAll(tx, scanRun, q, args...)
	if err != nil {
		return nil, err
	}
	for _, r := range cands {
		if r.WorkerID == workerID && r.StartStep == "" && y.Executing[r.ID] {
			continue
		}
		if r.WorkerID != workerID && now.Sub(r.UpdatedAt) < y.Grace && y.yields(r) {
			continue
		}
		if max := maxPerProject[r.Project]; max > 0 {
			var n int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM runs WHERE project=? AND status=`+lit(model.StatusRunning)+`
				AND `+in("waiting_for", protocol.HoldingAgent...), r.Project).Scan(&n); err != nil {
				return nil, err
			}
			if n >= max {
				continue
			}
		}
		lease := now.Add(leaseFor).UnixMilli()
		if _, err := tx.Exec(`UPDATE runs SET status=`+lit(model.StatusRunning)+`, waiting_for='', worker_id=?, lease_until=?, updated_at=?
			WHERE id=? AND status=`+lit(model.StatusQueued), workerID, lease, now.UnixMilli(), r.ID); err != nil {
			return nil, err
		}
		if err := s.recordChange(tx, ChangeRun, r.ID); err != nil {
			return nil, err
		}
		if err := s.commit(tx); err != nil {
			return nil, err
		}
		return s.GetRun(r.ID)
	}
	return nil, nil
}

func (s *Store) RenewLeases(workerID string, runIDs []string, leaseFor time.Duration) error {
	if len(runIDs) == 0 {
		return nil
	}
	args := []any{s.Now().Add(leaseFor).UnixMilli(), workerID}
	_, err := s.db.Exec(`UPDATE runs SET lease_until=? WHERE worker_id=? AND status=`+lit(model.StatusRunning)+`
		AND id IN (`+placeholders(runIDs, &args)+`)`, args...)
	return err
}

var ErrNotLeased = errors.New("run not running on this worker")

func (s *Store) RequeueForOS(id, workerID, goos string, requeue bool) error {
	leased := ` WHERE id=? AND worker_id=? AND status=` + lit(model.StatusRunning)
	q := `UPDATE runs SET requires_os=?` + leased
	args := []any{goos, id, workerID}
	if requeue {
		q = `UPDATE runs SET requires_os=?, status=` + lit(model.StatusQueued) + `, worker_id='', waiting_for='', lease_until=0,
			message=?, updated_at=?` + leased
		args = []any{goos, "requires " + model.OSName(goos) + " worker", s.Now().UnixMilli(), id, workerID}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return missingOr(tx, "runs", id, ErrNotLeased)
	}
	if requeue {
		msg := fmt.Sprintf("requires %s worker; returned to the queue by %s", model.OSName(goos), workerID)
		if err := s.insertEvent(tx, id, protocol.Event{Kind: protocol.EventInfo, Message: msg}); err != nil {
			return err
		}
	}
	if err := s.recordChange(tx, ChangeRun, id); err != nil {
		return err
	}
	return s.commit(tx)
}

func (s *Store) ReclaimActive(workerID string, runIDs []string, leaseFor time.Duration) error {
	if len(runIDs) == 0 {
		return nil
	}
	args := []any{s.Now().Add(leaseFor).UnixMilli(), s.Now().UnixMilli(), workerID}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ids, err := updateReturningIDs(tx, `UPDATE runs SET status=`+lit(model.StatusRunning)+`, lease_until=?, updated_at=?,
		message=CASE WHEN waiting_for='' THEN '' ELSE message END
		WHERE worker_id=? AND status=`+lit(model.StatusQueued)+` AND start_step='' AND id IN (`+placeholders(runIDs, &args)+`)`, args...)
	if err != nil || len(ids) == 0 {
		return err
	}
	if err := s.recordChanges(tx, ChangeRun, ids); err != nil {
		return err
	}
	return s.commit(tx)
}

func (s *Store) LostActive(workerID string, runIDs []string) ([]string, error) {
	if len(runIDs) == 0 {
		return nil, nil
	}
	var args []any
	q := `SELECT id FROM runs WHERE id IN (` + placeholders(runIDs, &args) + `) AND NOT (worker_id=? AND status=` + lit(model.StatusRunning) + `)`
	return queryAll(s.db, scanString, q, append(args, workerID)...)
}

func (s *Store) RequeueExpired() (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	now := s.Now().UnixMilli()
	ids, err := updateReturningIDs(tx, `UPDATE runs SET status=`+lit(model.StatusQueued)+`,
		message=CASE WHEN waiting_for='' THEN 'worker lease expired; requeued' ELSE message END, updated_at=?
		WHERE status=`+lit(model.StatusRunning)+` AND lease_until < ?`, now, now)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	if err := s.recordChanges(tx, ChangeRun, ids); err != nil {
		return 0, err
	}
	return int64(len(ids)), s.commit(tx)
}

func (s *Store) UpdateRun(id, workerID string, u protocol.RunUpdate) error {
	if !model.WorkerReportable(u.Status) {
		return fmt.Errorf("invalid run status %q", u.Status)
	}
	q := `UPDATE runs SET status=?, current_step=?, waiting_for=?, message=?, repo=CASE WHEN ?='' THEN repo ELSE ? END,
		branch=?, pr_url=?, cost_usd=?, state=?, updated_at=?, start_step='', failure_kind=?, error_step=?, error_step_type=?
		WHERE id=? AND worker_id=? AND status=` + lit(model.StatusRunning)
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(q, u.Status, u.CurrentStep, u.WaitingFor, u.Message, u.Repo, u.Repo, u.Branch, u.PRURL, u.CostUSD,
		string(u.State), s.Now().UnixMilli(), u.FailureKind, u.ErrorStep, u.ErrorStepType, id, workerID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("run %s not leased by %s: %w", id, workerID, ErrNotFound)
	}
	if len(u.Calls) > 0 {
		var project string
		if err := tx.QueryRow(`SELECT project FROM runs WHERE id=?`, id).Scan(&project); err != nil {
			return err
		}
		if err := s.insertCalls(tx, id, "", project, workerID, u.Calls); err != nil {
			return err
		}
	}
	if err := s.recordChange(tx, ChangeRun, id); err != nil {
		return err
	}
	return s.commit(tx)
}

const operatorStatusSQL = `status=?, message=?, waiting_for='', failure_kind='', error_step='', error_step_type='', ` +
	clearCloseSQL + `, updated_at=?`

func (s *Store) SetStatus(id string, from []string, status, message string) error {
	if len(from) == 0 {
		return ErrConflict
	}
	args := []any{status, message, s.Now().UnixMilli(), id}
	n, err := s.execChange(ChangeRun, id, `UPDATE runs SET `+operatorStatusSQL+` WHERE id=? AND status IN (`+placeholders(from, &args)+`)`, args...)
	if err != nil {
		return activeRunErr(err)
	}
	if n == 0 {
		return missingOr(s.db, "runs", id, ErrConflict)
	}
	return nil
}

func (s *Store) RetryRun(id, startStep string) (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM cancels WHERE run_id=?`, id); err != nil {
		return 0, err
	}
	res, err := tx.Exec(`DELETE FROM decisions WHERE run_id=?`, id)
	if err != nil {
		return 0, err
	}
	cleared, _ := res.RowsAffected()
	now := s.Now().UnixMilli()
	res, err = tx.Exec(`UPDATE runs SET start_step=?, `+operatorStatusSQL+`
		WHERE id=? AND `+in("status", model.TerminalStatuses...)+`
		AND NOT (close_status=`+lit(protocol.CloseProcessing)+` AND close_lease_until >= ?)`,
		startStep, model.StatusQueued, "retry", now, id, now)
	if err != nil {
		return 0, activeRunErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		run, err := getRun(tx, id)
		if err != nil {
			return 0, err
		}
		if !model.Terminal(run.Status) {
			return 0, ErrConflict
		}
		return 0, ErrCloseInProgress
	}
	if err := s.recordChange(tx, ChangeRun, id); err != nil {
		return 0, err
	}
	if err := s.commit(tx); err != nil {
		return 0, err
	}
	return int(cleared), nil
}

var ErrRepoLocked = errors.New("run status does not allow changing repo")

func (s *Store) SetRepo(id, repo string) error {
	n, err := s.execChange(ChangeRun, id, `UPDATE runs SET repo=?, updated_at=? WHERE id=? AND `+in("status", model.StatusPending, model.StatusQueued),
		repo, s.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	if n == 0 {
		return missingOr(s.db, "runs", id, ErrRepoLocked)
	}
	return nil
}

func (s *Store) AddEvents(runID string, evs []protocol.Event) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, e := range evs {
		if err := s.insertEvent(tx, runID, e); err != nil {
			return err
		}
	}
	return s.commit(tx)
}

func (s *Store) insertEvent(db execer, runID string, e protocol.Event) error {
	ts := e.TS
	if ts.IsZero() {
		ts = s.Now()
	}
	_, err := db.Exec(`INSERT INTO events (run_id, ts, step, kind, message) VALUES (?,?,?,?,?)`, runID, ts.UnixMilli(), e.Step, e.Kind, e.Message)
	return err
}

const eventCols = `id, run_id, ts, step, kind, message`

func scanEvent(sc scanner) (protocol.Event, error) {
	var e protocol.Event
	var ts int64
	err := sc.Scan(&e.ID, &e.RunID, &ts, &e.Step, &e.Kind, &e.Message)
	e.TS = time.UnixMilli(ts).UTC()
	return e, err
}

func (s *Store) Events(runID string, afterID int64, limit int) ([]protocol.Event, error) {
	if limit <= 0 {
		limit = 1000
	}
	return queryAll(s.db, scanEvent, `SELECT `+eventCols+` FROM events WHERE run_id=? AND id>? ORDER BY id LIMIT ?`, runID, afterID, limit)
}

func (s *Store) Decide(d protocol.Decision) (bool, error) {
	n, err := s.execChange(ChangeRun, d.RunID, `INSERT INTO decisions (run_id, key, approved, comment, answers, changes, at) VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(run_id, key) DO NOTHING`,
		d.RunID, d.Key, d.Approved, d.Comment, jsonCol(d.Answers), d.Changes, s.Now().UnixMilli())
	return n == 1, err
}

func (s *Store) Cancel(runID string) error {
	_, err := s.execChange(ChangeRun, runID, `INSERT OR IGNORE INTO cancels (run_id) VALUES (?)`, runID)
	return err
}

func (s *Store) ClearCancel(runID string) error {
	_, err := s.execChange(ChangeRun, runID, `DELETE FROM cancels WHERE run_id=?`, runID)
	return err
}

func (s *Store) Control(runID string) (protocol.Control, error) {
	c := protocol.Control{Decisions: map[string]protocol.Decision{}}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM cancels WHERE run_id=?`, runID).Scan(&n); err != nil {
		return c, err
	}
	c.Cancelled = n > 0
	ds, err := queryAll(s.db, func(sc scanner) (protocol.Decision, error) {
		var d protocol.Decision
		var at int64
		if err := sc.Scan(&d.Key, &d.Approved, &d.Comment, jsonCol(&d.Answers), &d.Changes, &at); err != nil {
			return d, err
		}
		d.RunID, d.At = runID, time.UnixMilli(at).UTC()
		return d, nil
	}, `SELECT key, approved, comment, answers, changes, at FROM decisions WHERE run_id=?`, runID)
	for _, d := range ds {
		c.Decisions[d.Key] = d
	}
	return c, err
}

func (s *Store) CancelledActive(runIDs []string) ([]string, error) {
	if len(runIDs) == 0 {
		return nil, nil
	}
	var args []any
	return queryAll(s.db, scanString, `SELECT run_id FROM cancels WHERE run_id IN (`+placeholders(runIDs, &args)+`)`, args...)
}

func (s *Store) Heartbeat(id string, hb protocol.HeartbeatRequest) error {
	p, err := jsonText(hb.Projects)
	if err != nil {
		return err
	}
	a, err := jsonText(hb.ActiveRuns)
	if err != nil {
		return err
	}
	cf := ""
	if hb.Config != nil {
		if cf, err = jsonText(workerConfigs{Config: hb.Config, Base: hb.Base}); err != nil {
			return err
		}
	}
	up := ""
	if hb.Update != nil {
		if up, err = jsonText(hb.Update); err != nil {
			return err
		}
	}
	now := s.Now()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var prev workerRow
	var ls int64
	err = tx.QueryRow(`SELECT hostname, projects, active_runs, capacity, version, last_seen, config, os, arch, binary_sha, update_status
		FROM workers WHERE id=?`, id).Scan(&prev.hostname, &prev.projects, &prev.activeRuns, &prev.capacity, &prev.version, &ls,
		&prev.config, &prev.os, &prev.arch, &prev.binarySHA, &prev.update)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	cur := workerRow{hb.Hostname, p, a, hb.Capacity, hb.Version, cf, hb.OS, hb.Arch, hb.BinarySHA256, up}
	changed := errors.Is(err, sql.ErrNoRows) || prev != cur || now.Sub(time.UnixMilli(ls)) >= protocol.WorkerOnlineWindow
	if _, err := tx.Exec(`INSERT INTO workers (id, hostname, projects, active_runs, capacity, version, last_seen, stats, config, os, arch, binary_sha, update_status)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET hostname=excluded.hostname, projects=excluded.projects, active_runs=excluded.active_runs,
		capacity=excluded.capacity, version=excluded.version, last_seen=excluded.last_seen, stats=excluded.stats, config=excluded.config,
		os=excluded.os, arch=excluded.arch, binary_sha=excluded.binary_sha, update_status=excluded.update_status`,
		id, hb.Hostname, p, a, hb.Capacity, hb.Version, now.UnixMilli(), jsonCol(hb.Stats), cf, hb.OS, hb.Arch, hb.BinarySHA256, up); err != nil {
		return err
	}
	if !changed {
		return tx.Commit()
	}
	if err := s.recordChange(tx, ChangeWorker, id); err != nil {
		return err
	}
	return s.commit(tx)
}

type workerRow struct {
	hostname, projects, activeRuns string
	capacity                       int
	version, config, os, arch      string
	binarySHA, update              string
}

func (s *Store) ForceUpdate(id string) (bool, error) {
	n, err := s.execChange(ChangeWorker, id, `UPDATE workers SET update_force=1 WHERE id=?`, id)
	return n > 0, err
}

func (s *Store) TakeForceUpdate(id string) (bool, error) {
	var force bool
	err := s.db.QueryRow(`SELECT update_force FROM workers WHERE id=?`, id).Scan(&force)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !force) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	n, err := s.execChange(ChangeWorker, id, `UPDATE workers SET update_force=0 WHERE id=? AND update_force=1`, id)
	return n > 0, err
}

type workerConfigs struct {
	Config *protocol.WorkerConfig `json:"config"`
	Base   *protocol.WorkerConfig `json:"base"`
}

func (s *Store) Workers() ([]protocol.Worker, error) {
	now := s.Now()
	settings, err := allSettings[protocol.WorkerSettings](s.db, workerSettings)
	if err != nil {
		return nil, err
	}
	return queryAll(s.db, func(sc scanner) (protocol.Worker, error) {
		var w protocol.Worker
		var c workerConfigs
		var ls int64
		if err := sc.Scan(&w.ID, &w.Hostname, jsonCol(&w.Projects), jsonCol(&w.ActiveRuns), &w.Capacity, &w.Version, &ls,
			jsonCol(&w.Stats), jsonCol(&c), &w.OS, &w.Arch, &w.BinarySHA256, jsonCol(&w.Update), &w.UpdateForce); err != nil {
			return w, err
		}
		w.Config, w.Base = c.Config, c.Base
		w.Settings = settings[w.ID]
		w.Applied = w.Config != nil && w.Config.SettingsVersion == w.Settings.Version
		w.LastSeen = time.UnixMilli(ls).UTC()
		w.Online = now.Sub(w.LastSeen) < protocol.WorkerOnlineWindow
		return w, nil
	}, `SELECT id, hostname, projects, active_runs, capacity, version, last_seen, stats, config,
		os, arch, binary_sha, update_status, update_force FROM workers ORDER BY id`)
}

func (s *Store) WorkerSettings(id string) (protocol.WorkerSettings, error) {
	return getSettings[protocol.WorkerSettings](s.db, workerSettings, id)
}

func (s *Store) SetWorkerSettings(id string, ws protocol.WorkerSettings) (protocol.WorkerSettings, error) {
	ws.Version, ws.UpdatedAt = "", time.Time{}
	if ws.Empty() {
		return protocol.WorkerSettings{}, s.writeSettings(workerSettings, ChangeWorker, id, nil)
	}
	ws.Version, ws.UpdatedAt = s.newSettingsVersion()
	return ws, s.writeSettings(workerSettings, ChangeWorker, id, ws)
}

func (s *Store) AllProjectSettings() (map[string]protocol.ProjectSettings, error) {
	return allSettings[protocol.ProjectSettings](s.db, projectSettings)
}

func (s *Store) ProjectSettings(id string) (protocol.ProjectSettings, error) {
	return getSettings[protocol.ProjectSettings](s.db, projectSettings, id)
}

func (s *Store) SetProjectSettings(id string, ps protocol.ProjectSettings) (protocol.ProjectSettings, error) {
	ps.Normalize()
	ps.Version, ps.UpdatedAt = "", time.Time{}
	if ps.Empty() {
		return protocol.ProjectSettings{}, s.writeSettings(projectSettings, "", id, nil)
	}
	ps.Version, ps.UpdatedAt = s.newSettingsVersion()
	return ps, s.writeSettings(projectSettings, "", id, ps)
}

func (s *Store) StatusCounts(project string) (map[string]int, error) {
	type count struct {
		status string
		n      int
	}
	counts, err := queryAll(s.db, func(sc scanner) (count, error) {
		var c count
		return c, sc.Scan(&c.status, &c.n)
	}, `SELECT CASE WHEN status=`+lit(model.StatusFailed)+` AND closed_at>0 THEN 'closed' ELSE status END AS st, COUNT(*)
		FROM runs WHERE project=? GROUP BY st`, project)
	out := map[string]int{}
	for _, c := range counts {
		out[c.status] = c.n
	}
	return out, err
}

const ingestCols = `id, project, title, briefing, labels, status, worker_id, task_key, task_url, run_id, error, created_at, updated_at, source, repo, title_auto`

func scanIngest(sc scanner) (*protocol.Ingest, error) {
	var in protocol.Ingest
	var c, u int64
	err := sc.Scan(&in.ID, &in.Project, &in.Title, &in.Briefing, jsonCol(&in.Labels), &in.Status, &in.WorkerID, &in.TaskKey,
		&in.TaskURL, &in.RunID, &in.Error, &c, &u, &in.Source, &in.Repo, &in.TitleAuto)
	if err != nil {
		return nil, err
	}
	in.CreatedAt, in.UpdatedAt = time.UnixMilli(c).UTC(), time.UnixMilli(u).UTC()
	return &in, nil
}

type NewIngest struct {
	Project, Title, Briefing string
	Labels                   []string
	Source                   string
	Repo                     string
	TitleAuto                bool
}

func (s *Store) CreateIngest(n NewIngest) (*protocol.Ingest, error) {
	id, err := s.insertIngest(s.db, n)
	if err != nil {
		return nil, err
	}
	return s.GetIngest(id)
}

func (s *Store) insertIngest(db execer, n NewIngest) (string, error) {
	if n.Source == "" {
		n.Source = protocol.SourceInbox
	}
	id := newID()
	now := s.Now().UnixMilli()
	_, err := db.Exec(`INSERT INTO ingests (id, project, title, briefing, labels, status, source, repo, title_auto, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		id, n.Project, n.Title, n.Briefing, jsonCol(n.Labels), protocol.IngestPending, n.Source, n.Repo, n.TitleAuto, now, now)
	return id, err
}

func (s *Store) GetIngest(id string) (*protocol.Ingest, error) {
	return queryOne(s.db, scanIngest, `SELECT `+ingestCols+` FROM ingests WHERE id=?`, id)
}

func (s *Store) ListIngests(project string, limit int) ([]*protocol.Ingest, error) {
	q := `SELECT ` + ingestCols + ` FROM ingests`
	var args []any
	if project != "" {
		q += ` WHERE project=?`
		args = append(args, project)
	}
	if limit <= 0 {
		limit = 100
	}
	return queryAll(s.db, scanIngest, q+` ORDER BY created_at DESC, rowid DESC LIMIT ?`, append(args, limit)...)
}

func (s *Store) ClaimIngests(workerID string, projects []string) ([]*protocol.Ingest, error) {
	if len(projects) == 0 {
		return nil, nil
	}
	now := s.Now()
	args := []any{workerID, now.UnixMilli()}
	ph := placeholders(projects, &args)
	args = append(args, now.Add(-ingestLease).UnixMilli())
	if _, err := s.db.Exec(`UPDATE ingests SET status=`+lit(protocol.IngestProcessing)+`, worker_id=?, updated_at=?
		WHERE project IN (`+ph+`) AND (status=`+lit(protocol.IngestPending)+`
		OR (status=`+lit(protocol.IngestProcessing)+` AND updated_at < ?))`, args...); err != nil {
		return nil, err
	}
	list, err := queryAll(s.db, scanIngest, `SELECT `+ingestCols+` FROM ingests
		WHERE status=`+lit(protocol.IngestProcessing)+` AND worker_id=? ORDER BY created_at`, workerID)
	for _, in := range list {
		in.InternalKey = internalKey(in.ID)
	}
	return list, err
}

func (s *Store) RenewIngests(workerID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	args := []any{s.Now().UnixMilli(), workerID}
	_, err := s.db.Exec(`UPDATE ingests SET updated_at=? WHERE worker_id=? AND status=`+lit(protocol.IngestProcessing)+`
		AND id IN (`+placeholders(ids, &args)+`)`, args...)
	return err
}

func (s *Store) RenewIngestClaim(id, workerID string) error {
	res, err := s.db.Exec(`UPDATE ingests SET updated_at=? WHERE id=? AND worker_id=? AND status=`+lit(protocol.IngestProcessing),
		s.Now().UnixMilli(), id, workerID)
	return ingestClaimed(res, err, id, workerID)
}

func (s *Store) FinishIngest(id, workerID, taskKey, taskURL, title string) error {
	return s.endIngest(id, workerID, protocol.IngestDone, taskKey, taskURL, "", title)
}

func (s *Store) FailIngest(id, workerID, errMsg string) error {
	return s.endIngest(id, workerID, protocol.IngestFailed, "", "", errMsg, "")
}

func (s *Store) endIngest(id, workerID, status, taskKey, taskURL, errMsg, title string) error {
	res, err := s.db.Exec(`UPDATE ingests SET status=?, task_key=?, task_url=?, run_id='', error=?, title=CASE WHEN ?='' THEN title ELSE ? END, updated_at=?
		WHERE id=? AND worker_id=? AND status=`+lit(protocol.IngestProcessing),
		status, taskKey, taskURL, errMsg, title, title, s.Now().UnixMilli(), id, workerID)
	return ingestClaimed(res, err, id, workerID)
}

func ingestClaimed(res sql.Result, err error, id, workerID string) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("ingest %s not claimed by %s: %w", id, workerID, ErrNotFound)
	}
	return nil
}

func (s *Store) SetIngestRun(id, runID string) error {
	_, err := s.db.Exec(`UPDATE ingests SET run_id=?, updated_at=? WHERE id=?`, runID, s.Now().UnixMilli(), id)
	return err
}

var ErrNotRetryable = errors.New("ingest not retryable")

func (s *Store) MarkIngestRunFailed(id string, t model.Task, errMsg string) error {
	res, err := s.db.Exec(`UPDATE ingests SET status=`+lit(protocol.IngestRunFailed)+`, task_json=?, error=?, updated_at=?
		WHERE id=? AND status=`+lit(protocol.IngestDone)+` AND run_id=''`,
		jsonCol(t), errMsg, s.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotRetryable
	}
	return nil
}

func (s *Store) BeginIngestRunRetry(id string) (*protocol.Ingest, model.Task, error) {
	var t model.Task
	tx, err := s.db.Begin()
	if err != nil {
		return nil, t, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE ingests SET status=`+lit(protocol.IngestDone)+`, error='', updated_at=?
		WHERE id=? AND status=`+lit(protocol.IngestRunFailed), s.Now().UnixMilli(), id)
	if err != nil {
		return nil, t, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, t, ErrNotRetryable
	}
	if err := tx.QueryRow(`SELECT task_json FROM ingests WHERE id=?`, id).Scan(jsonCol(&t)); err != nil {
		return nil, t, fmt.Errorf("ingest %s: stored task: %w", id, err)
	}
	if err := tx.Commit(); err != nil {
		return nil, t, err
	}
	in, err := s.GetIngest(id)
	return in, t, err
}

func (s *Store) ActiveRunForTask(project, taskKey string) (*protocol.Run, error) {
	return activeRunForTask(s.db, project, taskKey)
}

func activeRunForTask(db queryer, project, taskKey string) (*protocol.Run, error) {
	return queryOne(db, scanRun, `SELECT `+runCols+` FROM runs WHERE project=? AND task_key=? AND `+in("status", model.ActiveStatuses...)+`
		ORDER BY created_at DESC LIMIT 1`, project, taskKey)
}

func (s *Store) RetryIngest(id string) error {
	res, err := s.db.Exec(`UPDATE ingests SET status=`+lit(protocol.IngestPending)+`, worker_id='', error='', updated_at=?
		WHERE id=? AND status=`+lit(protocol.IngestFailed), s.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return missingOr(s.db, "ingests", id, ErrNotRetryable)
	}
	return nil
}

func (s *Store) CreateAttachment(project, name, mime string, data []byte) (*protocol.Attachment, error) {
	id := attachments.NewID()
	sum := sha256.Sum256(data)
	now := s.Now()
	if _, err := s.db.Exec(`INSERT INTO attachments (id, project, name, mime, size, sha256, data, created_at) VALUES (?,?,?,?,?,?,?,?)`,
		id, project, name, mime, len(data), hex.EncodeToString(sum[:]), data, now.UnixMilli()); err != nil {
		return nil, err
	}
	return &protocol.Attachment{ID: id, Project: project, Name: name, Mime: mime, Size: int64(len(data)),
		CreatedAt: time.UnixMilli(now.UnixMilli()).UTC()}, nil
}

func (s *Store) GetAttachment(id string) (*protocol.Attachment, []byte, error) {
	var a protocol.Attachment
	var name sql.NullString
	var data []byte
	var c int64
	err := s.db.QueryRow(`SELECT id, project, name, mime, size, data, created_at FROM attachments WHERE id=?`, id).
		Scan(&a.ID, &a.Project, &name, &a.Mime, &a.Size, &data, &c)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	a.Name, a.CreatedAt = name.String, time.UnixMilli(c).UTC()
	return &a, data, nil
}
