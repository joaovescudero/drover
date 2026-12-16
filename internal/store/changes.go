package store

import (
	"database/sql"
	"errors"
	"time"
)

const changesSchema = `
CREATE TABLE IF NOT EXISTS changes (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  ts INTEGER NOT NULL,
  kind TEXT NOT NULL,
  ref_id TEXT NOT NULL
);
`

const (
	ChangeRun    = "run"
	ChangeQueue  = "queue"
	ChangeWorker = "worker"
)

type Change struct {
	Seq   int64
	TS    time.Time
	Kind  string
	RefID string
}

func (s *Store) recordChange(ex execer, kind, id string) error {
	if id == "" {
		return nil
	}
	_, err := ex.Exec(`INSERT INTO changes (ts, kind, ref_id) VALUES (?,?,?)`, s.Now().UnixMilli(), kind, id)
	return err
}

func (s *Store) recordChanges(ex execer, kind string, ids []string) error {
	for _, id := range ids {
		if err := s.recordChange(ex, kind, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) notify() {
	if s.OnChange != nil {
		s.OnChange()
	}
}

func (s *Store) commit(tx *sql.Tx) error {
	if err := tx.Commit(); err != nil {
		return err
	}
	s.notify()
	return nil
}

func updateReturningIDs(tx *sql.Tx, q string, args ...any) ([]string, error) {
	return queryAll(tx, scanString, q+` RETURNING id`, args...)
}

func (s *Store) Changes(after int64, limit int) ([]Change, error) {
	if limit <= 0 {
		limit = 1000
	}
	return queryAll(s.db, func(sc scanner) (Change, error) {
		var c Change
		var ts int64
		err := sc.Scan(&c.Seq, &ts, &c.Kind, &c.RefID)
		c.TS = time.UnixMilli(ts).UTC()
		return c, err
	}, `SELECT seq, ts, kind, ref_id FROM changes WHERE seq > ? ORDER BY seq LIMIT ?`, after, limit)
}

func (s *Store) CountChanges(after int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM changes WHERE seq > ?`, after).Scan(&n)
	return n, err
}

func (s *Store) ChangeBounds() (min, max int64, err error) {
	max, err = lastSeq(s.db, "changes")
	if err != nil {
		return 0, 0, err
	}
	var m sql.NullInt64
	if err := s.db.QueryRow(`SELECT MIN(seq) FROM changes`).Scan(&m); err != nil {
		return 0, 0, err
	}
	if !m.Valid {
		return max + 1, max, nil
	}
	return m.Int64, max, nil
}

func (s *Store) LastEventID() (int64, error) { return lastSeq(s.db, "events") }

func (s *Store) CountEvents(runID string, after int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM events WHERE run_id=? AND id > ?`, runID, after).Scan(&n)
	return n, err
}

func lastSeq(db queryer, table string) (int64, error) {
	var n int64
	err := db.QueryRow(`SELECT seq FROM sqlite_sequence WHERE name=?`, table).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return n, err
}

func (s *Store) PruneChanges(maxAge time.Duration, maxRows int) (int64, error) {
	var total int64
	if maxAge > 0 {
		res, err := s.db.Exec(`DELETE FROM changes WHERE ts < ?`, s.Now().Add(-maxAge).UnixMilli())
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		total += n
	}
	if maxRows > 0 {
		res, err := s.db.Exec(`DELETE FROM changes WHERE seq <= (SELECT MAX(seq) FROM changes) - ?`, maxRows)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
	}
	return total, nil
}

func (s *Store) MarkWorkersOffline(from, to time.Time) (int, error) {
	if !to.After(from) {
		return 0, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	ids, err := queryAll(tx, scanString, `SELECT id FROM workers WHERE last_seen > ? AND last_seen <= ?`, from.UnixMilli(), to.UnixMilli())
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	if err := s.recordChanges(tx, ChangeWorker, ids); err != nil {
		return 0, err
	}
	return len(ids), s.commit(tx)
}

func (s *Store) execChange(kind, id, q string, args ...any) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(q, args...)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return 0, err
	}
	if err := s.recordChange(tx, kind, id); err != nil {
		return 0, err
	}
	return n, s.commit(tx)
}
