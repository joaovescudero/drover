package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

var activeRunIndex = `CREATE UNIQUE INDEX IF NOT EXISTS runs_active_task ON runs(project, task_key)
  WHERE ` + in("status", model.ActiveStatuses...) + `;`

var runsSchema = schema{ddl: `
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
CREATE TABLE IF NOT EXISTS seen_tasks (
  project TEXT NOT NULL,
  task_key TEXT NOT NULL,
  first_seen INTEGER NOT NULL,
  PRIMARY KEY (project, task_key)
);
`, columns: []column{
	{"runs", "failure_kind", "TEXT NOT NULL DEFAULT ''"},
	{"runs", "error_step", "TEXT NOT NULL DEFAULT ''"},
	{"runs", "error_step_type", "TEXT NOT NULL DEFAULT ''"},
	{"runs", "source", "TEXT NOT NULL DEFAULT ''"},
	{"runs", "closed_at", "INTEGER NOT NULL DEFAULT 0"},
	{"runs", "close_status", "TEXT NOT NULL DEFAULT ''"},
	{"runs", "close_comment", "TEXT NOT NULL DEFAULT ''"},
	{"runs", "close_pr", "INTEGER NOT NULL DEFAULT 0"},
	{"runs", "close_error", "TEXT NOT NULL DEFAULT ''"},
	{"runs", "close_lease_until", "INTEGER NOT NULL DEFAULT 0"},
	{"runs", "close_worker", "TEXT NOT NULL DEFAULT ''"},
	{"runs", "close_done", "TEXT NOT NULL DEFAULT ''"},
	{"runs", "requires_os", "TEXT NOT NULL DEFAULT ''"},
}}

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
	now := s.now().UnixMilli()
	id := s.newID()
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
		project, taskKey, s.now().UnixMilli())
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
	n, err := exec(tx, q, u.Status, u.CurrentStep, u.WaitingFor, u.Message, u.Repo, u.Repo, u.Branch, u.PRURL, u.CostUSD,
		string(u.State), s.now().UnixMilli(), u.FailureKind, u.ErrorStep, u.ErrorStepType, id, workerID)
	if err != nil {
		return err
	}
	if n == 0 {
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
	args := []any{status, message, s.now().UnixMilli(), id}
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
	cleared, err := exec(tx, `DELETE FROM decisions WHERE run_id=?`, id)
	if err != nil {
		return 0, err
	}
	now := s.now().UnixMilli()
	n, err := exec(tx, `UPDATE runs SET start_step=?, `+operatorStatusSQL+`
		WHERE id=? AND `+in("status", model.TerminalStatuses...)+`
		AND NOT (close_status=`+lit(protocol.CloseProcessing)+` AND close_lease_until >= ?)`,
		startStep, model.StatusQueued, "retry", now, id, now)
	if err != nil {
		return 0, activeRunErr(err)
	}
	if n == 0 {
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
		repo, s.now().UnixMilli(), id)
	if err != nil {
		return err
	}
	if n == 0 {
		return missingOr(s.db, "runs", id, ErrRepoLocked)
	}
	return nil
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

func (s *Store) ActiveRunForTask(project, taskKey string) (*protocol.Run, error) {
	return activeRunForTask(s.db, project, taskKey)
}

func activeRunForTask(db queryer, project, taskKey string) (*protocol.Run, error) {
	return queryOne(db, scanRun, `SELECT `+runCols+` FROM runs WHERE project=? AND task_key=? AND `+in("status", model.ActiveStatuses...)+`
		ORDER BY created_at DESC LIMIT 1`, project, taskKey)
}
