package store

import (
	"errors"
	"fmt"
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

var ingestsSchema = schema{ddl: `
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
`, columns: []column{
	{"ingests", "source", "TEXT NOT NULL DEFAULT '" + protocol.SourceInbox + "'"},
	{"ingests", "repo", "TEXT NOT NULL DEFAULT ''"},
	{"ingests", "title_auto", "INTEGER NOT NULL DEFAULT 0"},
	{"ingests", "task_json", "TEXT NOT NULL DEFAULT ''"},
}}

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
	id := s.newID()
	now := s.now().UnixMilli()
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
	now := s.now()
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
	args := []any{s.now().UnixMilli(), workerID}
	_, err := s.db.Exec(`UPDATE ingests SET updated_at=? WHERE worker_id=? AND status=`+lit(protocol.IngestProcessing)+`
		AND id IN (`+placeholders(ids, &args)+`)`, args...)
	return err
}

func (s *Store) RenewIngestClaim(id, workerID string) error {
	n, err := exec(s.db, `UPDATE ingests SET updated_at=? WHERE id=? AND worker_id=? AND status=`+lit(protocol.IngestProcessing),
		s.now().UnixMilli(), id, workerID)
	return ingestClaimed(n, err, id, workerID)
}

func (s *Store) FinishIngest(id, workerID, taskKey, taskURL, title string) error {
	return s.endIngest(id, workerID, protocol.IngestDone, taskKey, taskURL, "", title)
}

func (s *Store) FailIngest(id, workerID, errMsg string) error {
	return s.endIngest(id, workerID, protocol.IngestFailed, "", "", errMsg, "")
}

func (s *Store) endIngest(id, workerID, status, taskKey, taskURL, errMsg, title string) error {
	n, err := exec(s.db, `UPDATE ingests SET status=?, task_key=?, task_url=?, run_id='', error=?, title=CASE WHEN ?='' THEN title ELSE ? END, updated_at=?
		WHERE id=? AND worker_id=? AND status=`+lit(protocol.IngestProcessing),
		status, taskKey, taskURL, errMsg, title, title, s.now().UnixMilli(), id, workerID)
	return ingestClaimed(n, err, id, workerID)
}

func ingestClaimed(n int64, err error, id, workerID string) error {
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("ingest %s not claimed by %s: %w", id, workerID, ErrNotFound)
	}
	return nil
}

func (s *Store) SetIngestRun(id, runID string) error {
	_, err := s.db.Exec(`UPDATE ingests SET run_id=?, updated_at=? WHERE id=?`, runID, s.now().UnixMilli(), id)
	return err
}

var ErrNotRetryable = errors.New("ingest not retryable")

func (s *Store) MarkIngestRunFailed(id string, t model.Task, errMsg string) error {
	n, err := exec(s.db, `UPDATE ingests SET status=`+lit(protocol.IngestRunFailed)+`, task_json=?, error=?, updated_at=?
		WHERE id=? AND status=`+lit(protocol.IngestDone)+` AND run_id=''`,
		jsonCol(t), errMsg, s.now().UnixMilli(), id)
	if err != nil {
		return err
	}
	if n == 0 {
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
	n, err := exec(tx, `UPDATE ingests SET status=`+lit(protocol.IngestDone)+`, error='', updated_at=?
		WHERE id=? AND status=`+lit(protocol.IngestRunFailed), s.now().UnixMilli(), id)
	if err != nil {
		return nil, t, err
	}
	if n == 0 {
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

func (s *Store) RetryIngest(id string) error {
	n, err := exec(s.db, `UPDATE ingests SET status=`+lit(protocol.IngestPending)+`, worker_id='', error='', updated_at=?
		WHERE id=? AND status=`+lit(protocol.IngestFailed), s.now().UnixMilli(), id)
	if err != nil {
		return err
	}
	if n == 0 {
		return missingOr(s.db, "ingests", id, ErrNotRetryable)
	}
	return nil
}
