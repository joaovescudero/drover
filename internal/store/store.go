// Package store persists runs, events, approvals and workers in SQLite.
package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"

	_ "modernc.org/sqlite"
)

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("not found")

// ErrConflict is returned when a conditional status transition finds the run
// in a status other than the expected ones (it changed concurrently).
var ErrConflict = errors.New("conflict")

type Store struct {
	db *sql.DB
	// OnChange, when set, is called after every commit that wrote rows to
	// changes or events (the server wakes the stream hub with it). Set it
	// before the store is used concurrently.
	OnChange func()
	// WorkerOnline is the window a heartbeat keeps a worker online; a
	// heartbeat after a longer silence records a worker change.
	WorkerOnline time.Duration
}

const schema = `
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
CREATE UNIQUE INDEX IF NOT EXISTS runs_active_task ON runs(project, task_key)
  WHERE status IN ('pending','queued','running');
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
	db.SetMaxOpenConns(1) // sqlite: serialize writers, avoids SQLITE_BUSY
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	// additive migrations (ignore "duplicate column")
	for _, m := range []string{
		`ALTER TABLE decisions ADD COLUMN answers TEXT NOT NULL DEFAULT '[]'`,
		`ALTER TABLE decisions ADD COLUMN changes INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE runs ADD COLUMN failure_kind TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE runs ADD COLUMN error_step TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE runs ADD COLUMN error_step_type TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE ingests ADD COLUMN source TEXT NOT NULL DEFAULT 'inbox'`,
		`ALTER TABLE workers ADD COLUMN stats TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE workers ADD COLUMN config TEXT NOT NULL DEFAULT ''`,
	} {
		if _, err := db.Exec(m); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return nil, fmt.Errorf("migrate: %w", err)
		}
	}
	for _, c := range []struct{ table, col, def string }{
		{"ingests", "repo", "TEXT NOT NULL DEFAULT ''"},
		// 1 when the user typed no title (inbox): the worker generates one.
		{"ingests", "title_auto", "INTEGER NOT NULL DEFAULT 0"},
		{"runs", "source", "TEXT NOT NULL DEFAULT ''"},
		// task the worker created, kept so a run_failed ingest can retry
		// CreateRun without the tracker; never exposed in protocol.Ingest.
		{"ingests", "task_json", "TEXT NOT NULL DEFAULT ''"},
		// Closing a failed run (operator): closed_at marks it handled; the
		// close_* columns track the external part (tracker/PR) done by a worker.
		{"runs", "closed_at", "INTEGER NOT NULL DEFAULT 0"},
		{"runs", "close_status", "TEXT NOT NULL DEFAULT ''"},
		{"runs", "close_comment", "TEXT NOT NULL DEFAULT ''"},
		{"runs", "close_pr", "INTEGER NOT NULL DEFAULT 0"},
		{"runs", "close_error", "TEXT NOT NULL DEFAULT ''"},
		{"runs", "close_lease_until", "INTEGER NOT NULL DEFAULT 0"},
		{"runs", "close_worker", "TEXT NOT NULL DEFAULT ''"},
		{"runs", "close_done", "TEXT NOT NULL DEFAULT ''"}, // comma-separated protocol.CloseStep*
		// GOOS the task's os: label requires (model.RequiredOS); '' = any worker.
		{"runs", "requires_os", "TEXT NOT NULL DEFAULT ''"},
		// Worker self-update: the binary each worker runs, its update report
		// (protocol.UpdateStatus JSON) and an operator "update now" not yet
		// taken by a heartbeat.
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
	if _, err := db.Exec(autopilotSchema); err != nil {
		return nil, fmt.Errorf("migrate autopilot: %w", err)
	}
	if _, err := db.Exec(usageSchema); err != nil {
		return nil, fmt.Errorf("migrate usage: %w", err)
	}
	if _, err := db.Exec(queueSchema); err != nil {
		return nil, fmt.Errorf("migrate queues: %w", err)
	}
	if _, err := db.Exec(pingSchema); err != nil {
		return nil, fmt.Errorf("migrate pings: %w", err)
	}
	if _, err := db.Exec(changesSchema); err != nil {
		return nil, fmt.Errorf("migrate changes: %w", err)
	}
	if _, err := db.Exec(deviceSchema); err != nil {
		return nil, fmt.Errorf("migrate devices: %w", err)
	}
	return &Store{db: db, WorkerOnline: defaultWorkerOnline}, nil
}

// addColumn adds a column unless `pragma table_info` already lists it.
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

const runCols = `id, project, task_key, task_title, task_url, repo, status, current_step, waiting_for, message,
 worker_id, branch, pr_url, cost_usd, state, start_step, created_at, updated_at, lease_until, failure_kind, source,
 closed_at, close_status, close_comment, close_error, requires_os`

func scanRun(sc interface{ Scan(...any) error }) (*protocol.Run, error) {
	var r protocol.Run
	var state string
	var c, u, l, closed int64
	err := sc.Scan(&r.ID, &r.Project, &r.TaskKey, &r.TaskTitle, &r.TaskURL, &r.Repo, &r.Status, &r.CurrentStep,
		&r.WaitingFor, &r.Message, &r.WorkerID, &r.Branch, &r.PRURL, &r.CostUSD, &state, &r.StartStep, &c, &u, &l, &r.FailureKind, &r.Source,
		&closed, &r.CloseStatus, &r.CloseComment, &r.CloseError, &r.RequiresOS)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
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

// CreateRun inserts a run. Returns (nil, nil) if an active run for the task exists.
func (s *Store) CreateRun(project, taskKey, title, url, repo, status string, taskJSON []byte) (*protocol.Run, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	id, err := insertRun(tx, project, taskKey, title, url, repo, status, taskJSON)
	if err != nil || id == "" {
		return nil, err
	}
	if err := s.commit(tx); err != nil {
		return nil, err
	}
	return s.GetRun(id)
}

// insertRun inserts a run row and returns its id. It returns ("", nil) when
// an active run for the task already exists (runs_active_task UNIQUE).
//
// requires_os comes from the task's `os:` labels (model.RequiredOS). An
// invalid or conflicting label creates the run already failed (failure_kind
// task) with the parse error as its message and an error event, instead of
// leaving it queued where no worker would ever take it.
func insertRun(db execer, project, taskKey, title, url, repo, status string, taskJSON []byte) (string, error) {
	now := time.Now().UnixMilli()
	id := newID()
	requiresOS, failureKind, message := "", "", ""
	var t struct {
		Labels []string `json:"labels"`
	}
	if len(taskJSON) > 0 {
		json.Unmarshal(taskJSON, &t)
	}
	if goos, err := model.RequiredOS(t.Labels); err != nil {
		status, failureKind, message = protocol.StatusFailed, protocol.FailureTask, err.Error()
	} else {
		requiresOS = goos
	}
	_, err := db.Exec(`INSERT INTO runs (id, project, task_key, task_title, task_url, repo, status, task_json, created_at, updated_at,
		requires_os, failure_kind, message)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, project, taskKey, title, url, repo, status, string(taskJSON), now, now,
		requiresOS, failureKind, message)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return "", nil
		}
		return "", err
	}
	if err := recordChange(db, ChangeRun, id); err != nil {
		return "", err
	}
	if message != "" {
		if _, err := db.Exec(`INSERT INTO events (run_id, ts, step, kind, message) VALUES (?,?,?,?,?)`, id, now, "", "error", message); err != nil {
			return "", err
		}
	}
	return id, nil
}

// CreateRunIfUnseen marks a task as seen and creates its run in one
// transaction, so a failed run insert leaves no seen_tasks row and the next
// intake poll retries the task. first is false when the task was already
// seen. When an active run for the task already exists the task is still
// marked seen and (nil, true, nil) is returned.
func (s *Store) CreateRunIfUnseen(project, taskKey, title, url, repo, status string, taskJSON []byte) (run *protocol.Run, first bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT OR IGNORE INTO seen_tasks (project, task_key, first_seen) VALUES (?,?,?)`,
		project, taskKey, time.Now().UnixMilli())
	if err != nil {
		return nil, false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, false, nil
	}
	id, err := insertRun(tx, project, taskKey, title, url, repo, status, taskJSON)
	if err != nil {
		return nil, false, err
	}
	if err := s.commit(tx); err != nil {
		return nil, false, err
	}
	if id == "" {
		return nil, true, nil
	}
	// after Commit: with MaxOpenConns(1) using s.db inside the tx would deadlock
	run, err = s.GetRun(id)
	return run, true, err
}

// MarkSeen records a task as discovered; returns true the first time.
func (s *Store) MarkSeen(project, taskKey string) (bool, error) {
	res, err := s.db.Exec(`INSERT OR IGNORE INTO seen_tasks (project, task_key, first_seen) VALUES (?,?,?)`,
		project, taskKey, time.Now().UnixMilli())
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *Store) TaskJSON(runID string) ([]byte, error) {
	var t string
	err := s.db.QueryRow(`SELECT task_json FROM runs WHERE id=?`, runID).Scan(&t)
	return []byte(t), err
}

func (s *Store) GetRun(id string) (*protocol.Run, error) {
	return scanRun(s.db.QueryRow(`SELECT `+runCols+` FROM runs WHERE id=?`, id))
}

// ListRuns lists runs, newest first. Empty filters match everything.
func (s *Store) ListRuns(project, status string, limit int) ([]*protocol.Run, error) {
	return s.ListRunsBy(project, status, "", limit)
}

// ListRunsBy is ListRuns with a source filter ("autopilot"; "manual" = not autopilot).
func (s *Store) ListRunsBy(project, status, source string, limit int) ([]*protocol.Run, error) {
	q := `SELECT ` + runCols + ` FROM runs WHERE 1=1`
	var args []any
	if project != "" {
		q += ` AND project=?`
		args = append(args, project)
	}
	switch source {
	case "":
	case "manual":
		q += ` AND source=''`
	default:
		q += ` AND source=?`
		args = append(args, source)
	}
	if status != "" {
		q += ` AND status IN (` + placeholders(strings.Split(status, ","), &args) + `)`
	}
	if limit <= 0 {
		limit = 200
	}
	q += ` ORDER BY updated_at DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*protocol.Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		r.State = nil // keep list payload small
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListOpenFailedRuns returns every failed run that was not closed by the
// operator (the dashboard's "Falhas" tab), with no limit, oldest update
// first. Source filters like ListRunsBy.
func (s *Store) ListOpenFailedRuns(project, source string) ([]*protocol.Run, error) {
	q := `SELECT ` + runCols + ` FROM runs WHERE status=? AND closed_at=0`
	args := []any{protocol.StatusFailed}
	if project != "" {
		q += ` AND project=?`
		args = append(args, project)
	}
	switch source {
	case "":
	case "manual":
		q += ` AND source=''`
	default:
		q += ` AND source=?`
		args = append(args, source)
	}
	rows, err := s.db.Query(q+` ORDER BY updated_at`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*protocol.Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		r.State = nil
		out = append(out, r)
	}
	return out, rows.Err()
}

func placeholders(vals []string, args *[]any) string {
	ph := make([]string, len(vals))
	for i, v := range vals {
		ph[i] = "?"
		*args = append(*args, v)
	}
	return strings.Join(ph, ",")
}

// Yield makes a lease step aside for a less loaded worker: a queued run that
// is not pinned to the caller is skipped while it has been queued for less
// than Grace, when Projects lists, for its project, a peer OS able to run it
// (any OS for a run without requires_os, else that OS). Once Grace passes
// anyone may take it, so a peer that does not lease (draining, bundle missing,
// stale heartbeat) only delays the run.
type Yield struct {
	// Projects maps a project to the OSes (lowercase GOOS, "" when not
	// reported) of the less loaded workers serving it.
	Projects map[string]map[string]bool
	Grace    time.Duration
	// Executing holds the runs the leasing worker reported as still executing
	// in its last heartbeat. Such a run, requeued because a renewal failed, is
	// not leased back: the worker would keep its current execution and the
	// fresh lease would wipe the gate it waits on (waiting_for). The worker's
	// next heartbeat reclaims it intact (ReclaimActive).
	Executing map[string]bool
	// Unassigned maps a project to the online workers that no longer serve
	// it (hosts or the worker's projects changed). A queued run sticky to one
	// of them is free for any worker: only its own worker could lease it, and
	// that worker never asks for the project again (initech #2184/#2186 waited
	// 2h queued on mac after mac left the project's hosts).
	Unassigned map[string][]string
}

// yields reports whether a peer listed in y could take r.
func (y Yield) yields(r *protocol.Run) bool {
	peers := y.Projects[r.Project]
	if len(peers) == 0 {
		return false
	}
	return r.RequiresOS == "" || peers[r.RequiresOS]
}

// Lease atomically assigns the oldest eligible queued run of the given
// projects to a worker. A run with a sticky worker (it has a workspace there)
// is only given to that worker unless it went offline more than `stickyFor`.
// A run requiring an OS (requires_os) is only given to a worker of that OS;
// a worker that does not report one (workerOS "") only gets runs without
// requirement. The filter is in the query, before the candidate LIMIT, so
// runs waiting for another OS never starve the others.
func (s *Store) Lease(workerID, workerOS string, projects []string, leaseFor, stickyFor time.Duration, maxPerProject map[string]int) (*protocol.Run, error) {
	return s.LeaseYielding(workerID, workerOS, projects, leaseFor, stickyFor, maxPerProject, Yield{})
}

// LeaseYielding is Lease that skips the runs y leaves to other workers.
func (s *Store) LeaseYielding(workerID, workerOS string, projects []string, leaseFor, stickyFor time.Duration, maxPerProject map[string]int, y Yield) (*protocol.Run, error) {
	if len(projects) == 0 {
		return nil, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := time.Now()
	var args []any
	q := `SELECT ` + runCols + ` FROM runs WHERE status='queued' AND project IN (` + placeholders(projects, &args) + `)
	  AND (worker_id='' OR worker_id=? OR worker_id NOT IN (SELECT id FROM workers WHERE last_seen > ?)`
	args = append(args, workerID, now.Add(-stickyFor).UnixMilli())
	for _, p := range projects {
		if ids := y.Unassigned[p]; len(ids) > 0 {
			args = append(args, p)
			q += ` OR (project=? AND worker_id IN (` + placeholders(ids, &args) + `))`
		}
	}
	q += `)`
	if goos := strings.ToLower(strings.TrimSpace(workerOS)); goos != "" {
		q += ` AND (requires_os='' OR requires_os=?)`
		args = append(args, goos)
	} else {
		q += ` AND requires_os=''`
	}
	q += ` ORDER BY (worker_id=?) DESC, created_at ASC LIMIT 20`
	args = append(args, workerID)
	rows, err := tx.Query(q, args...)
	if err != nil {
		return nil, err
	}
	var cands []*protocol.Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		cands = append(cands, r)
	}
	rows.Close()
	for _, r := range cands {
		if r.WorkerID == workerID && r.StartStep == "" && y.Executing[r.ID] {
			continue
		}
		if r.WorkerID != workerID && now.Sub(r.UpdatedAt) < y.Grace && y.yields(r) {
			continue
		}
		if max := maxPerProject[r.Project]; max > 0 {
			var n int
			// Runs parked on CI / review / approval do not count: they hold no agent.
			// Runs waiting for a free agent slot on their host (slot) still do.
			if err := tx.QueryRow(`SELECT COUNT(*) FROM runs WHERE project=? AND status='running' AND waiting_for IN ('','slot')`, r.Project).Scan(&n); err != nil {
				return nil, err
			}
			if n >= max {
				continue
			}
		}
		lease := now.Add(leaseFor).UnixMilli()
		// A leased run executes from the start (or start_step), so any gate it
		// was parked on before a requeue no longer applies: the engine reports
		// it again when it reaches one.
		if _, err := tx.Exec(`UPDATE runs SET status='running', waiting_for='', worker_id=?, lease_until=?, updated_at=? WHERE id=? AND status='queued'`,
			workerID, lease, now.UnixMilli(), r.ID); err != nil {
			return nil, err
		}
		if err := recordChange(tx, ChangeRun, r.ID); err != nil {
			return nil, err
		}
		if err := s.commit(tx); err != nil {
			return nil, err
		}
		return s.GetRun(r.ID)
	}
	return nil, nil
}

// RenewLeases extends leases for runs a worker reports as active.
func (s *Store) RenewLeases(workerID string, runIDs []string, leaseFor time.Duration) error {
	if len(runIDs) == 0 {
		return nil
	}
	args := []any{time.Now().Add(leaseFor).UnixMilli(), workerID}
	_, err := s.db.Exec(`UPDATE runs SET lease_until=? WHERE worker_id=? AND status='running' AND id IN (`+placeholders(runIDs, &args)+`)`, args...)
	return err
}

// ErrNotLeased is returned when a run is not running leased by the worker.
var ErrNotLeased = errors.New("run not running on this worker")

// RequeueForOS gives a run back to the queue because its task requires
// another OS than the leasing worker's (found when the worker refreshed the
// task). It records requires_os and clears the worker affinity and the
// lease, so only a worker of that OS takes it next. With requeue false it
// only records requires_os (the worker has that OS and keeps running it).
// Returns ErrNotFound for an unknown run and ErrNotLeased when the run is
// not running on workerID.
func (s *Store) RequeueForOS(id, workerID, goos string, requeue bool) error {
	now := time.Now().UnixMilli()
	q := `UPDATE runs SET requires_os=? WHERE id=? AND worker_id=? AND status='running'`
	args := []any{goos, id, workerID}
	if requeue {
		q = `UPDATE runs SET requires_os=?, status='queued', worker_id='', waiting_for='', lease_until=0, message=?, updated_at=?
			WHERE id=? AND worker_id=? AND status='running'`
		args = []any{goos, "requires " + model.OSName(goos) + " worker", now, id, workerID}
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
		var x string
		if err := tx.QueryRow(`SELECT id FROM runs WHERE id=?`, id).Scan(&x); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		return ErrNotLeased
	}
	if requeue {
		msg := fmt.Sprintf("requires %s worker; returned to the queue by %s", model.OSName(goos), workerID)
		if _, err := tx.Exec(`INSERT INTO events (run_id, ts, step, kind, message) VALUES (?,?,?,?,?)`, id, now, "", "info", msg); err != nil {
			return err
		}
	}
	if err := recordChange(tx, ChangeRun, id); err != nil {
		return err
	}
	return s.commit(tx)
}

// ReclaimActive gives back to workerID the runs it reports as still
// executing but that were requeued meanwhile (lease expired while the host
// slept or lost the server for a while). Without this the same worker would
// lease them again and execute them twice.
//
// The waiting state (waiting_for and the gate prompt in message) kept by
// RequeueExpired survives the reclaim: the engine reports a gate only once, so
// the row must still say the run waits for approval/input/checks/review.
// A fresh Lease resets it instead.
func (s *Store) ReclaimActive(workerID string, runIDs []string, leaseFor time.Duration) error {
	if len(runIDs) == 0 {
		return nil
	}
	args := []any{time.Now().Add(leaseFor).UnixMilli(), time.Now().UnixMilli(), workerID}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ids, err := updateReturningIDs(tx, `UPDATE runs SET status='running', lease_until=?, updated_at=?,
		message=CASE WHEN waiting_for='' THEN '' ELSE message END
		WHERE worker_id=? AND status='queued' AND start_step='' AND id IN (`+placeholders(runIDs, &args)+`)`, args...)
	if err != nil || len(ids) == 0 {
		return err
	}
	if err := recordChanges(tx, ChangeRun, ids); err != nil {
		return err
	}
	return s.commit(tx)
}

// LostActive returns the runs a worker reports as executing that it no
// longer owns (finished, or leased by another worker): it must stop them.
func (s *Store) LostActive(workerID string, runIDs []string) ([]string, error) {
	if len(runIDs) == 0 {
		return nil, nil
	}
	var args []any
	q := `SELECT id FROM runs WHERE id IN (` + placeholders(runIDs, &args) + `) AND NOT (worker_id=? AND status='running')`
	args = append(args, workerID)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		rows.Scan(&id)
		out = append(out, id)
	}
	return out, rows.Err()
}

// RequeueExpired returns runs whose worker stopped renewing back to the queue.
// The worker affinity is kept so the same host resumes its workspace. A run
// parked on a gate keeps waiting_for and its prompt (message) so ReclaimActive
// can hand it back to the same worker intact; Lease clears waiting_for when
// the run is started fresh instead.
func (s *Store) RequeueExpired() (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	ids, err := updateReturningIDs(tx, `UPDATE runs SET status='queued',
		message=CASE WHEN waiting_for='' THEN 'worker lease expired; requeued' ELSE message END, updated_at=?
		WHERE status='running' AND lease_until < ?`, time.Now().UnixMilli(), time.Now().UnixMilli())
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	if err := recordChanges(tx, ChangeRun, ids); err != nil {
		return 0, err
	}
	return int64(len(ids)), s.commit(tx)
}

// UpdateRun applies a worker update. Only the leasing worker may update: it
// returns an error wrapping ErrNotFound when the run is not leased by
// workerID (or no longer running). Any other error is a store failure.
func (s *Store) UpdateRun(id, workerID string, u protocol.RunUpdate) error {
	if !protocol.WorkerReportable(u.Status) {
		return fmt.Errorf("invalid run status %q", u.Status)
	}
	q := `UPDATE runs SET status=?, current_step=?, waiting_for=?, message=?, repo=CASE WHEN ?='' THEN repo ELSE ? END,
		branch=?, pr_url=?, cost_usd=?, state=?, updated_at=?, start_step='', failure_kind=?, error_step=?, error_step_type=?
		WHERE id=? AND worker_id=? AND status='running'`
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(q, u.Status, u.CurrentStep, u.WaitingFor, u.Message, u.Repo, u.Repo, u.Branch, u.PRURL, u.CostUSD,
		string(u.State), time.Now().UnixMilli(), u.FailureKind, u.ErrorStep, u.ErrorStepType, id, workerID)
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
		if err := insertCalls(tx, id, "", project, workerID, u.Calls); err != nil {
			return err
		}
	}
	if err := recordChange(tx, ChangeRun, id); err != nil {
		return err
	}
	return s.commit(tx)
}

const setStatusSQL = `UPDATE runs SET status=?, start_step=CASE WHEN ?='' THEN start_step ELSE ? END, message=?, waiting_for='',
		failure_kind='', error_step='', error_step_type='', ` + clearCloseSQL + `, updated_at=? WHERE id=?`

// AnyStatus matches every run status: a from-set for unconditional
// transitions (mainly tests forcing a run into a given status).
var AnyStatus = []string{protocol.StatusPending, protocol.StatusQueued, protocol.StatusRunning,
	protocol.StatusSucceeded, protocol.StatusFailed, protocol.StatusCancelled}

// SetStatus is used by admins (start, cancel). It is a compare-and-set:
// the run only moves to status when its current status is one of from.
// Returns ErrNotFound when the run does not exist and ErrConflict when it is
// in another status; the row is left unchanged in both cases.
func (s *Store) SetStatus(id string, from []string, status, startStep, message string) error {
	if len(from) == 0 {
		return ErrConflict
	}
	args := []any{status, startStep, startStep, message, time.Now().UnixMilli(), id}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(setStatusSQL+` AND status IN (`+placeholders(from, &args)+`)`, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n > 0 {
		if err := recordChange(tx, ChangeRun, id); err != nil {
			return err
		}
		return s.commit(tx)
	}
	var one int
	if err := tx.QueryRow(`SELECT 1 FROM runs WHERE id=?`, id).Scan(&one); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	return ErrConflict
}

// RetryRun requeues a finished run from startStep. In one transaction it
// clears the cancel flag and every stored approval/ask decision (the retried
// attempt resets visit counters, so old `<step>#<visit>` keys would match and
// be applied without asking again) and applies the SetStatus update, only
// if the run is terminal. Nothing is changed if the update fails (ErrNotFound,
// ErrConflict when the run is not terminal, so a failed retry never drops a
// live cancel, ErrCloseInProgress while a
// worker holds the run's close job with a live lease, or a constraint such as
// another active run for the same task). The close check lives in the
// update's WHERE, so a claim racing the retry is caught too. Returns how many
// decisions were deleted.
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
	now := time.Now().UnixMilli()
	res, err = tx.Exec(setStatusSQL+` AND status IN (?, ?, ?) AND NOT (close_status='processing' AND close_lease_until >= ?)`,
		protocol.StatusQueued, startStep, startStep, "retry", now, id,
		protocol.StatusSucceeded, protocol.StatusFailed, protocol.StatusCancelled, now)
	if err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var status string
		if err := tx.QueryRow(`SELECT status FROM runs WHERE id=?`, id).Scan(&status); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return 0, ErrNotFound
			}
			return 0, err
		}
		if !protocol.Terminal(status) {
			return 0, ErrConflict
		}
		return 0, ErrCloseInProgress
	}
	if err := recordChange(tx, ChangeRun, id); err != nil {
		return 0, err
	}
	if err := s.commit(tx); err != nil {
		return 0, err
	}
	return int(cleared), nil
}

// ErrRepoLocked is returned by SetRepo when the run's status no longer allows
// changing its repo (only pending/queued runs can be re-routed).
var ErrRepoLocked = errors.New("run status does not allow changing repo")

// SetRepo re-routes a pending or queued run to repo. The status check is part
// of the update, so a run leased (or finished) concurrently is left alone.
// Returns ErrNotFound or ErrRepoLocked when nothing changed.
func (s *Store) SetRepo(id, repo string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE runs SET repo=?, updated_at=? WHERE id=? AND status IN (?, ?)`,
		repo, time.Now().UnixMilli(), id, protocol.StatusPending, protocol.StatusQueued)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n > 0 {
		if err := recordChange(tx, ChangeRun, id); err != nil {
			return err
		}
		return s.commit(tx)
	}
	var x string
	if err := tx.QueryRow(`SELECT id FROM runs WHERE id=?`, id).Scan(&x); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	return ErrRepoLocked
}

// ---- events

func (s *Store) AddEvents(runID string, evs []protocol.Event) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	st, err := tx.Prepare(`INSERT INTO events (run_id, ts, step, kind, message) VALUES (?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer st.Close()
	for _, e := range evs {
		ts := e.TS
		if ts.IsZero() {
			ts = time.Now()
		}
		if _, err := st.Exec(runID, ts.UnixMilli(), e.Step, e.Kind, e.Message); err != nil {
			return err
		}
	}
	return s.commit(tx)
}

func (s *Store) Events(runID string, afterID int64, limit int) ([]protocol.Event, error) {
	if limit <= 0 {
		limit = 1000
	}
	rows, err := s.db.Query(`SELECT id, run_id, ts, step, kind, message FROM events WHERE run_id=? AND id>? ORDER BY id LIMIT ?`, runID, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []protocol.Event
	for rows.Next() {
		var e protocol.Event
		var ts int64
		if err := rows.Scan(&e.ID, &e.RunID, &ts, &e.Step, &e.Kind, &e.Message); err != nil {
			return nil, err
		}
		e.TS = time.UnixMilli(ts).UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}

// ---- control

// Decide records the decision for (run_id, key) unless one already exists;
// an existing decision is never overwritten. It reports whether it was stored.
func (s *Store) Decide(d protocol.Decision) (bool, error) {
	ans, _ := json.Marshal(d.Answers)
	n, err := s.execChange(ChangeRun, d.RunID, `INSERT INTO decisions (run_id, key, approved, comment, answers, changes, at) VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(run_id, key) DO NOTHING`,
		d.RunID, d.Key, d.Approved, d.Comment, string(ans), d.Changes, time.Now().UnixMilli())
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
	var x string
	err := s.db.QueryRow(`SELECT run_id FROM cancels WHERE run_id=?`, runID).Scan(&x)
	c.Cancelled = err == nil
	rows, err := s.db.Query(`SELECT key, approved, comment, answers, changes, at FROM decisions WHERE run_id=?`, runID)
	if err != nil {
		return c, err
	}
	defer rows.Close()
	for rows.Next() {
		var d protocol.Decision
		var at int64
		var ans string
		if err := rows.Scan(&d.Key, &d.Approved, &d.Comment, &ans, &d.Changes, &at); err != nil {
			return c, err
		}
		json.Unmarshal([]byte(ans), &d.Answers)
		d.RunID, d.At = runID, time.UnixMilli(at).UTC()
		c.Decisions[d.Key] = d
	}
	return c, rows.Err()
}

func (s *Store) CancelledActive(runIDs []string) ([]string, error) {
	if len(runIDs) == 0 {
		return nil, nil
	}
	var args []any
	rows, err := s.db.Query(`SELECT run_id FROM cancels WHERE run_id IN (`+placeholders(runIDs, &args)+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		rows.Scan(&id)
		out = append(out, id)
	}
	return out, rows.Err()
}

// ---- workers

func (s *Store) Heartbeat(id string, hb protocol.HeartbeatRequest) error {
	p, _ := json.Marshal(hb.Projects)
	a, _ := json.Marshal(hb.ActiveRuns)
	st := ""
	if hb.Stats != nil {
		b, _ := json.Marshal(hb.Stats)
		st = string(b)
	}
	cf := ""
	if hb.Config != nil {
		b, _ := json.Marshal(workerConfigs{Config: hb.Config, Base: hb.Base})
		cf = string(b)
	}
	up := ""
	if hb.Update != nil {
		b, _ := json.Marshal(hb.Update)
		up = string(b)
	}
	now := time.Now()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// A worker change (stream) only when something the workers list shows
	// moved: CPU/RAM stats alone, sent every beat, do not count.
	var prev workerRow
	var ls int64
	err = tx.QueryRow(`SELECT hostname, projects, active_runs, capacity, version, last_seen, config, os, arch, binary_sha, update_status
		FROM workers WHERE id=?`, id).Scan(&prev.hostname, &prev.projects, &prev.activeRuns, &prev.capacity, &prev.version, &ls,
		&prev.config, &prev.os, &prev.arch, &prev.binarySHA, &prev.update)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	cur := workerRow{hb.Hostname, string(p), string(a), hb.Capacity, hb.Version, cf, hb.OS, hb.Arch, hb.BinarySHA256, up}
	changed := errors.Is(err, sql.ErrNoRows) || prev != cur || now.Sub(time.UnixMilli(ls)) >= s.WorkerOnline
	if _, err := tx.Exec(`INSERT INTO workers (id, hostname, projects, active_runs, capacity, version, last_seen, stats, config, os, arch, binary_sha, update_status)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET hostname=excluded.hostname, projects=excluded.projects, active_runs=excluded.active_runs,
		capacity=excluded.capacity, version=excluded.version, last_seen=excluded.last_seen, stats=excluded.stats, config=excluded.config,
		os=excluded.os, arch=excluded.arch, binary_sha=excluded.binary_sha, update_status=excluded.update_status`,
		id, hb.Hostname, string(p), string(a), hb.Capacity, hb.Version, now.UnixMilli(), st, cf, hb.OS, hb.Arch, hb.BinarySHA256, up); err != nil {
		return err
	}
	if !changed {
		return tx.Commit()
	}
	if err := recordChange(tx, ChangeWorker, id); err != nil {
		return err
	}
	return s.commit(tx)
}

// workerRow holds the workers columns a heartbeat can change that the
// workers list shows (everything but last_seen and stats).
type workerRow struct {
	hostname, projects, activeRuns string
	capacity                       int
	version, config, os, arch      string
	binarySHA, update              string
}

// ForceUpdate marks an operator "update now" for a worker, taken by its next
// heartbeat. It returns false when the worker never checked in.
func (s *Store) ForceUpdate(id string) (bool, error) {
	n, err := s.execChange(ChangeWorker, id, `UPDATE workers SET update_force=1 WHERE id=?`, id)
	return n > 0, err
}

// TakeForceUpdate clears a pending "update now" and reports whether there
// was one (so it is handed to the worker once).
func (s *Store) TakeForceUpdate(id string) (bool, error) {
	n, err := s.execChange(ChangeWorker, id, `UPDATE workers SET update_force=0 WHERE id=? AND update_force=1`, id)
	return n > 0, err
}

type workerConfigs struct {
	Config *protocol.WorkerConfig `json:"config"`
	Base   *protocol.WorkerConfig `json:"base"`
}

// Workers lists known workers with their latest stats/config and the
// server-side settings (Applied compares the two versions).
func (s *Store) Workers(onlineWithin time.Duration) ([]protocol.Worker, error) {
	settings, err := s.allWorkerSettings()
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT id, hostname, projects, active_runs, capacity, version, last_seen, stats, config,
		os, arch, binary_sha, update_status, update_force FROM workers ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []protocol.Worker
	for rows.Next() {
		var w protocol.Worker
		var p, a, st, cf, up string
		var ls int64
		if err := rows.Scan(&w.ID, &w.Hostname, &p, &a, &w.Capacity, &w.Version, &ls, &st, &cf,
			&w.OS, &w.Arch, &w.BinarySHA256, &up, &w.UpdateForce); err != nil {
			return nil, err
		}
		if up != "" {
			w.Update = &protocol.UpdateStatus{}
			if json.Unmarshal([]byte(up), w.Update) != nil {
				w.Update = nil
			}
		}
		json.Unmarshal([]byte(p), &w.Projects)
		json.Unmarshal([]byte(a), &w.ActiveRuns)
		if st != "" {
			w.Stats = &protocol.HostStats{}
			if json.Unmarshal([]byte(st), w.Stats) != nil {
				w.Stats = nil
			}
		}
		if cf != "" {
			var c workerConfigs
			if json.Unmarshal([]byte(cf), &c) == nil {
				w.Config, w.Base = c.Config, c.Base
			}
		}
		w.Settings = settings[w.ID]
		w.Applied = w.Config != nil && w.Config.SettingsVersion == w.Settings.Version
		w.LastSeen = time.UnixMilli(ls).UTC()
		w.Online = time.Since(w.LastSeen) < onlineWithin
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *Store) allWorkerSettings() (map[string]protocol.WorkerSettings, error) {
	rows, err := s.db.Query(`SELECT id, data FROM worker_settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]protocol.WorkerSettings{}
	for rows.Next() {
		var id, data string
		if err := rows.Scan(&id, &data); err != nil {
			return nil, err
		}
		var ws protocol.WorkerSettings
		if err := json.Unmarshal([]byte(data), &ws); err != nil {
			return nil, fmt.Errorf("worker %s settings: %w", id, err)
		}
		out[id] = ws
	}
	return out, rows.Err()
}

// WorkerSettings returns a worker's server-side overrides (zero value: none).
func (s *Store) WorkerSettings(id string) (protocol.WorkerSettings, error) {
	var ws protocol.WorkerSettings
	var data string
	err := s.db.QueryRow(`SELECT data FROM worker_settings WHERE id=?`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return ws, nil
	}
	if err != nil {
		return ws, err
	}
	return ws, json.Unmarshal([]byte(data), &ws)
}

// SetWorkerSettings stores overrides, stamping a new Version and UpdatedAt.
// Settings with nothing set delete the row (back to worker.yaml).
func (s *Store) SetWorkerSettings(id string, ws protocol.WorkerSettings) (protocol.WorkerSettings, error) {
	ws.Version, ws.UpdatedAt = "", time.Time{}
	if ws.Capacity == nil && ws.AgentSlots == nil && ws.KeepAwake == nil && ws.AutoUpdate == nil && ws.Projects == nil && len(ws.Skills) == 0 && len(ws.MCPServers) == 0 {
		_, err := s.execChange(ChangeWorker, id, `DELETE FROM worker_settings WHERE id=?`, id)
		return protocol.WorkerSettings{}, err
	}
	now := time.Now().UTC()
	ws.Version = strconv.FormatInt(now.UnixNano(), 36)
	ws.UpdatedAt = now
	b, _ := json.Marshal(ws)
	_, err := s.execChange(ChangeWorker, id, `INSERT INTO worker_settings (id, data, updated_at) VALUES (?,?,?)
		ON CONFLICT(id) DO UPDATE SET data=excluded.data, updated_at=excluded.updated_at`, id, string(b), now.UnixMilli())
	return ws, err
}

// AllProjectSettings returns every project's server-side overrides.
func (s *Store) AllProjectSettings() (map[string]protocol.ProjectSettings, error) {
	rows, err := s.db.Query(`SELECT id, data FROM project_settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]protocol.ProjectSettings{}
	for rows.Next() {
		var id, data string
		if err := rows.Scan(&id, &data); err != nil {
			return nil, err
		}
		var ps protocol.ProjectSettings
		if err := json.Unmarshal([]byte(data), &ps); err != nil {
			return nil, fmt.Errorf("project %s settings: %w", id, err)
		}
		out[id] = ps
	}
	return out, rows.Err()
}

// ProjectSettings returns a project's server-side overrides (zero value: none).
func (s *Store) ProjectSettings(id string) (protocol.ProjectSettings, error) {
	var ps protocol.ProjectSettings
	var data string
	err := s.db.QueryRow(`SELECT data FROM project_settings WHERE id=?`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return ps, nil
	}
	if err != nil {
		return ps, err
	}
	return ps, json.Unmarshal([]byte(data), &ps)
}

// SetProjectSettings stores overrides, stamping a new Version and UpdatedAt.
// Settings with nothing set delete the row (back to project.yaml).
func (s *Store) SetProjectSettings(id string, ps protocol.ProjectSettings) (protocol.ProjectSettings, error) {
	ps.Normalize()
	ps.Version, ps.UpdatedAt = "", time.Time{}
	if ps.Empty() {
		_, err := s.db.Exec(`DELETE FROM project_settings WHERE id=?`, id)
		return protocol.ProjectSettings{}, err
	}
	now := time.Now().UTC()
	ps.Version = strconv.FormatInt(now.UnixNano(), 36)
	ps.UpdatedAt = now
	b, _ := json.Marshal(ps)
	_, err := s.db.Exec(`INSERT INTO project_settings (id, data, updated_at) VALUES (?,?,?)
		ON CONFLICT(id) DO UPDATE SET data=excluded.data, updated_at=excluded.updated_at`, id, string(b), now.UnixMilli())
	return ps, err
}

// StatusCounts returns run counts by status for a project. Failed runs the
// operator closed count as "closed", not "failed".
func (s *Store) StatusCounts(project string) (map[string]int, error) {
	rows, err := s.db.Query(`SELECT CASE WHEN status='failed' AND closed_at>0 THEN 'closed' ELSE status END AS st, COUNT(*)
		FROM runs WHERE project=? GROUP BY st`, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var st string
		var n int
		rows.Scan(&st, &n)
		out[st] = n
	}
	return out, rows.Err()
}

// ---- ingest

const ingestCols = `id, project, title, briefing, labels, status, worker_id, task_key, task_url, run_id, error, created_at, updated_at, source, repo, title_auto`

func scanIngest(sc interface{ Scan(...any) error }) (*protocol.Ingest, error) {
	var in protocol.Ingest
	var labels string
	var c, u int64
	err := sc.Scan(&in.ID, &in.Project, &in.Title, &in.Briefing, &labels, &in.Status, &in.WorkerID, &in.TaskKey,
		&in.TaskURL, &in.RunID, &in.Error, &c, &u, &in.Source, &in.Repo, &in.TitleAuto)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	json.Unmarshal([]byte(labels), &in.Labels)
	in.CreatedAt, in.UpdatedAt = time.UnixMilli(c).UTC(), time.UnixMilli(u).UTC()
	return &in, nil
}

// CreateIngest drops a briefing in a project's inbox. source is
// protocol.SourceInbox (default when empty), protocol.SourceErrorReport or
// protocol.SourceAutopilot.
func (s *Store) CreateIngest(project, title, briefing string, labels []string, source string) (*protocol.Ingest, error) {
	return s.CreateIngestFrom(project, title, briefing, labels, source, "")
}

// CreateInboxIngest is CreateIngest for an inbox briefing; titleAuto marks a
// title the user did not type (a fallback the worker replaces).
func (s *Store) CreateInboxIngest(project, title, briefing string, labels []string, titleAuto bool) (*protocol.Ingest, error) {
	id, err := insertIngest(s.db, project, title, briefing, labels, protocol.SourceInbox, "")
	if err != nil {
		return nil, err
	}
	if titleAuto {
		if _, err := s.db.Exec(`UPDATE ingests SET title_auto=1 WHERE id=?`, id); err != nil {
			return nil, err
		}
	}
	return s.GetIngest(id)
}

// CreateIngestFrom is CreateIngest with an optional repo hint (autopilot findings).
func (s *Store) CreateIngestFrom(project, title, briefing string, labels []string, source, repo string) (*protocol.Ingest, error) {
	id, err := insertIngest(s.db, project, title, briefing, labels, source, repo)
	if err != nil {
		return nil, err
	}
	return s.GetIngest(id)
}

type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// queryer is what both *sql.DB and *sql.Tx provide.
type queryer interface {
	execer
	QueryRow(query string, args ...any) *sql.Row
	Query(query string, args ...any) (*sql.Rows, error)
}

func insertIngest(db execer, project, title, briefing string, labels []string, source, repo string) (string, error) {
	if source == "" {
		source = protocol.SourceInbox
	}
	id := newID()
	l, _ := json.Marshal(labels)
	now := time.Now().UnixMilli()
	_, err := db.Exec(`INSERT INTO ingests (id, project, title, briefing, labels, status, source, repo, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		id, project, title, briefing, string(l), "pending", source, repo, now, now)
	return id, err
}

func (s *Store) GetIngest(id string) (*protocol.Ingest, error) {
	return scanIngest(s.db.QueryRow(`SELECT `+ingestCols+` FROM ingests WHERE id=?`, id))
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
	q += ` ORDER BY created_at DESC, rowid DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*protocol.Ingest
	for rows.Next() {
		in, err := scanIngest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

// ClaimIngests hands pending items (or ones stuck processing > 5 min) of
// the given projects to a worker.
func (s *Store) ClaimIngests(workerID string, projects []string) ([]*protocol.Ingest, error) {
	if len(projects) == 0 {
		return nil, nil
	}
	now := time.Now()
	args := []any{workerID, now.UnixMilli()}
	ph := placeholders(projects, &args)
	args = append(args, now.Add(-5*time.Minute).UnixMilli())
	if _, err := s.db.Exec(`UPDATE ingests SET status='processing', worker_id=?, updated_at=?
		WHERE project IN (`+ph+`) AND (status='pending' OR (status='processing' AND updated_at < ?))`, args...); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT `+ingestCols+` FROM ingests WHERE status='processing' AND worker_id=? ORDER BY created_at`, workerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*protocol.Ingest
	for rows.Next() {
		in, err := scanIngest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

// RenewIngests refreshes updated_at of the processing ingests workerID is
// still working on, so ClaimIngests does not hand them to another worker
// while this one is alive. Ingests of other workers are left alone.
func (s *Store) RenewIngests(workerID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	args := []any{time.Now().UnixMilli(), workerID}
	_, err := s.db.Exec(`UPDATE ingests SET updated_at=? WHERE worker_id=? AND status='processing' AND id IN (`+placeholders(ids, &args)+`)`, args...)
	return err
}

// FinishIngest records the outcome of an ingest. It returns an error wrapping
// ErrNotFound when the ingest is not claimed by workerID (or no longer
// processing). Any other error is a store failure.
func (s *Store) FinishIngest(id, workerID, taskKey, taskURL, runID, errMsg string) error {
	return s.finishIngest(id, workerID, taskKey, taskURL, runID, errMsg, "")
}

// FinishIngestTitled is FinishIngest for a created task that also replaces
// the ingest's title (one the worker generated), in the same update so the
// ingest is never seen done with its old title.
func (s *Store) FinishIngestTitled(id, workerID, taskKey, taskURL, title string) error {
	return s.finishIngest(id, workerID, taskKey, taskURL, "", "", title)
}

func (s *Store) finishIngest(id, workerID, taskKey, taskURL, runID, errMsg, title string) error {
	status := "done"
	if errMsg != "" {
		status = "failed"
	}
	res, err := s.db.Exec(`UPDATE ingests SET status=?, task_key=?, task_url=?, run_id=?, error=?, title=CASE WHEN ?='' THEN title ELSE ? END, updated_at=?
		WHERE id=? AND worker_id=? AND status='processing'`,
		status, taskKey, taskURL, runID, errMsg, title, title, time.Now().UnixMilli(), id, workerID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("ingest %s not claimed by %s: %w", id, workerID, ErrNotFound)
	}
	return nil
}

// SetIngestRun records the run created for a finished ingest.
func (s *Store) SetIngestRun(id, runID string) error {
	_, err := s.db.Exec(`UPDATE ingests SET run_id=?, updated_at=? WHERE id=?`, runID, time.Now().UnixMilli(), id)
	return err
}

// ErrNotRetryable: the ingest is not in a state its retry handles (e.g. it is
// not failed, or a concurrent retry already took it), so nothing was requeued.
var ErrNotRetryable = errors.New("ingest not retryable")

// MarkIngestRunFailed records that a finished ingest's tracker task exists but
// its run could not be created: status run_failed, the task kept for a retry.
// Only a done ingest without a run is changed.
func (s *Store) MarkIngestRunFailed(id, taskJSON, errMsg string) error {
	res, err := s.db.Exec(`UPDATE ingests SET status='run_failed', task_json=?, error=?, updated_at=? WHERE id=? AND status='done' AND run_id=''`,
		taskJSON, errMsg, time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotRetryable
	}
	return nil
}

// BeginIngestRunRetry claims a run_failed ingest for a retry of its run
// creation (back to done, error cleared) and returns it with its stored task.
// The conditional update makes concurrent retries exclusive: only one gets
// the row, the others get ErrNotRetryable.
func (s *Store) BeginIngestRunRetry(id string) (*protocol.Ingest, []byte, error) {
	res, err := s.db.Exec(`UPDATE ingests SET status='done', error='', updated_at=? WHERE id=? AND status='run_failed'`, time.Now().UnixMilli(), id)
	if err != nil {
		return nil, nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, nil, ErrNotRetryable
	}
	in, err := s.GetIngest(id)
	if err != nil {
		return nil, nil, err
	}
	var tj string
	if err := s.db.QueryRow(`SELECT task_json FROM ingests WHERE id=?`, id).Scan(&tj); err != nil {
		return nil, nil, err
	}
	return in, []byte(tj), nil
}

// ActiveRunForTask returns the pending/queued/running run of a task, the one
// that makes CreateRun return (nil, nil).
func (s *Store) ActiveRunForTask(project, taskKey string) (*protocol.Run, error) {
	return scanRun(s.db.QueryRow(`SELECT `+runCols+` FROM runs WHERE project=? AND task_key=? AND status IN ('pending','queued','running') ORDER BY created_at DESC LIMIT 1`, project, taskKey))
}

// RetryIngest moves a failed ingest back to pending. It returns ErrNotFound
// when the id does not exist and ErrNotRetryable when the ingest is not failed.
func (s *Store) RetryIngest(id string) error {
	res, err := s.db.Exec(`UPDATE ingests SET status='pending', worker_id='', error='', updated_at=? WHERE id=? AND status='failed'`, time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	if _, err := s.GetIngest(id); err != nil {
		return err
	}
	return ErrNotRetryable
}

// ---- attachments

// newAttachmentID returns "att_" + 16 random bytes (base64url, [A-Za-z0-9_-]).
func newAttachmentID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return "att_" + base64.RawURLEncoding.EncodeToString(b)
}

// CreateAttachment stores an uploaded file.
func (s *Store) CreateAttachment(project, name, mime string, data []byte) (*protocol.Attachment, error) {
	id := newAttachmentID()
	sum := sha256.Sum256(data)
	now := time.Now()
	if _, err := s.db.Exec(`INSERT INTO attachments (id, project, name, mime, size, sha256, data, created_at) VALUES (?,?,?,?,?,?,?,?)`,
		id, project, name, mime, len(data), hex.EncodeToString(sum[:]), data, now.UnixMilli()); err != nil {
		return nil, err
	}
	return &protocol.Attachment{ID: id, Project: project, Name: name, Mime: mime, Size: int64(len(data)),
		CreatedAt: time.UnixMilli(now.UnixMilli()).UTC()}, nil
}

// GetAttachment returns an attachment's metadata and bytes.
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
