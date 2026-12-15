package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

var ErrNotClosable = errors.New("run not closable")

var ErrCloseInProgress = errors.New("close in progress")

const CloseLease = 5 * time.Minute

const clearCloseSQL = `closed_at=0, close_status='', close_comment='', close_pr=0, close_error='', close_lease_until=0, close_worker='', close_done=''`

func (s *Store) CloseRun(id, comment string, closePR, taskExternal bool) error {
	now := time.Now().UnixMilli()
	n, err := s.execChange(ChangeRun, id, `UPDATE runs SET closed_at=?, close_comment=?,
		close_pr=CASE WHEN ? AND pr_url<>'' THEN 1 ELSE 0 END,
		close_status=CASE WHEN ? OR (? AND pr_url<>'') THEN 'pending' ELSE 'skipped' END,
		close_error='', close_lease_until=0, close_worker='', close_done='', updated_at=?
		WHERE id=? AND status='failed' AND closed_at=0`,
		now, comment, closePR, taskExternal, closePR, now, id)
	if err != nil {
		return err
	}
	if n == 0 {
		return s.notClosable(id)
	}
	return nil
}

func (s *Store) notClosable(id string) error {
	var x string
	if err := s.db.QueryRow(`SELECT id FROM runs WHERE id=?`, id).Scan(&x); err != nil {
		return ErrNotFound
	}
	return ErrNotClosable
}

func (s *Store) RetryClose(id string) error {
	n, err := s.execChange(ChangeRun, id, `UPDATE runs SET close_status='pending', close_error='', close_lease_until=0, close_worker='', updated_at=?
		WHERE id=? AND status='failed' AND closed_at>0 AND close_status='failed'`, time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	if n == 0 {
		return s.notClosable(id)
	}
	return nil
}

func (s *Store) HasPendingCloses(projects []string) (bool, error) {
	if len(projects) == 0 {
		return false, nil
	}
	var args []any
	q := `SELECT COUNT(*) FROM runs WHERE project IN (` + placeholders(projects, &args) + `) AND closed_at>0
		AND (close_status='pending' OR (close_status='processing' AND close_lease_until < ?))`
	args = append(args, time.Now().UnixMilli())
	var n int
	err := s.db.QueryRow(q, args...).Scan(&n)
	return n > 0, err
}

func (s *Store) ClaimCloses(workerID string, projects []string) ([]*protocol.CloseJob, error) {
	if len(projects) == 0 {
		return nil, nil
	}
	now := time.Now()
	args := []any{workerID, now.Add(CloseLease).UnixMilli()}
	ph := placeholders(projects, &args)
	args = append(args, now.UnixMilli())
	if err := s.claimCloses(args, ph); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT `+runCols+`, close_pr, close_done FROM runs WHERE close_status='processing' AND close_worker=? ORDER BY closed_at`, workerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*protocol.CloseJob
	for rows.Next() {
		var closePR bool
		var done string
		r, err := scanRun(scanExtra{rows, []any{&closePR, &done}})
		if err != nil {
			return nil, err
		}
		out = append(out, &protocol.CloseJob{Run: r, ClosePR: closePR, Done: splitDone(done)})
	}
	return out, rows.Err()
}

func (s *Store) claimCloses(args []any, ph string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ids, err := updateReturningIDs(tx, `UPDATE runs SET close_status='processing', close_worker=?, close_lease_until=?
		WHERE project IN (`+ph+`) AND status='failed' AND closed_at>0
		AND (close_status='pending' OR (close_status='processing' AND close_lease_until < ?))`, args...)
	if err != nil || len(ids) == 0 {
		return err
	}
	if err := recordChanges(tx, ChangeRun, ids); err != nil {
		return err
	}
	return s.commit(tx)
}

type scanExtra struct {
	sc    interface{ Scan(...any) error }
	extra []any
}

func (x scanExtra) Scan(dest ...any) error { return x.sc.Scan(append(dest, x.extra...)...) }

func (s *Store) RenewCloses(workerID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	args := []any{time.Now().Add(CloseLease).UnixMilli(), workerID}
	_, err := s.db.Exec(`UPDATE runs SET close_lease_until=? WHERE close_worker=? AND close_status='processing' AND id IN (`+placeholders(ids, &args)+`)`, args...)
	return err
}

func (s *Store) ClosingBy(id, workerID string) bool {
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM runs WHERE id=? AND close_worker=? AND close_status='processing'`, id, workerID).Scan(&n)
	return n > 0
}

func (s *Store) FinishClose(id, workerID string, ok bool, errMsg string, notes []protocol.Note, done []string) error {
	status := protocol.CloseDone
	if !ok {
		status = protocol.CloseFailed
		if errMsg == "" {
			errMsg = "close failed"
		}
	} else {
		errMsg = ""
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	const claimed = `id=? AND close_worker=? AND close_status='processing' AND closed_at>0`
	var stored string
	if err := tx.QueryRow(`SELECT close_done FROM runs WHERE `+claimed, id, workerID).Scan(&stored); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("close of run %s not claimed by %s: %w", id, workerID, ErrNotFound)
		}
		return err
	}
	merged := strings.Join(mergeDone(splitDone(stored), done), ",")
	res, err := tx.Exec(`UPDATE runs SET close_status=?, close_error=?, close_done=?, close_lease_until=0, updated_at=?
		WHERE `+claimed,
		status, errMsg, merged, time.Now().UnixMilli(), id, workerID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("close of run %s not claimed by %s: %w", id, workerID, ErrNotFound)
	}
	if len(notes) > 0 {
		if err := appendNotes(tx, id, notes); err != nil {
			return err
		}
	}
	if err := recordChange(tx, ChangeRun, id); err != nil {
		return err
	}
	return s.commit(tx)
}

func splitDone(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func mergeDone(a, b []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, x := range append(append([]string(nil), a...), b...) {
		x = strings.TrimSpace(x)
		if x == "" || strings.Contains(x, ",") || seen[x] {
			continue
		}
		seen[x] = true
		out = append(out, x)
	}
	return out
}

func appendNotes(tx queryer, id string, notes []protocol.Note) error {
	var raw string
	if err := tx.QueryRow(`SELECT state FROM runs WHERE id=?`, id).Scan(&raw); err != nil {
		return err
	}
	st := map[string]json.RawMessage{}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &st); err != nil {
			return fmt.Errorf("run state: %w", err)
		}
	}
	var cur []protocol.Note
	if n, ok := st["notes"]; ok {
		json.Unmarshal(n, &cur)
	}
	b, err := json.Marshal(append(cur, notes...))
	if err != nil {
		return err
	}
	st["notes"] = b
	out, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE runs SET state=? WHERE id=?`, string(out), id)
	return err
}
