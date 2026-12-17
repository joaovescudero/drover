package store

import (
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

var eventsSchema = schema{ddl: `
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
`, columns: []column{
	{"decisions", "answers", "TEXT NOT NULL DEFAULT '[]'"},
	{"decisions", "changes", "INTEGER NOT NULL DEFAULT 0"},
}}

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
		ts = s.now()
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
		d.RunID, d.Key, d.Approved, d.Comment, jsonCol(d.Answers), d.Changes, s.now().UnixMilli())
	return n == 1, err
}

func (s *Store) Cancel(runID string) error {
	n, err := s.execChange(ChangeRun, runID, `INSERT OR IGNORE INTO cancels (run_id)
		SELECT id FROM runs WHERE id=? AND status=`+lit(model.StatusRunning), runID)
	if err != nil || n > 0 {
		return err
	}
	status, err := queryOne(s.db, scanString, `SELECT status FROM runs WHERE id=?`, runID)
	if err != nil {
		return err
	}
	if status != model.StatusRunning {
		return ErrConflict
	}
	return nil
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

func (s *Store) LastEventID() (int64, error) { return lastSeq(s.db, "events") }

func (s *Store) CountEvents(runID string, after int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM events WHERE run_id=? AND id > ?`, runID, after).Scan(&n)
	return n, err
}
