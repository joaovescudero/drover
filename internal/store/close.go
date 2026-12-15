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

// ErrNotClosable: the run is not failed, or it is already closed (and its
// external part is not in a state a retry handles).
var ErrNotClosable = errors.New("run not closable")

// ErrCloseInProgress: a worker holds the run's close job with a live lease;
// retry after it finishes or the lease expires.
var ErrCloseInProgress = errors.New("close in progress")

// CloseLease is how long a worker holds a close job without renewing it
// (heartbeat ActiveCloses) before another worker of the project may take it.
const CloseLease = 5 * time.Minute

// clearCloseSQL resets every close_* column: a retried run is a normal run
// again. RetryRun refuses while a worker holds the close job with a live lease.
const clearCloseSQL = `closed_at=0, close_status='', close_comment='', close_pr=0, close_error='', close_lease_until=0, close_worker='', close_done=''`

// CloseRun closes a failed run: it leaves the attention areas right away and
// its external part (tracker comment/transition, PR) is queued for a worker
// (close_status pending). taskExternal tells whether the task lives in an
// external tracker; when it does not and there is no PR to close the external
// part is skipped. One conditional update, so of two racing closes (or a
// close and a retry) only one wins. Returns ErrNotFound or ErrNotClosable.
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

// RetryClose queues again the external part of a closed run whose last
// attempt failed. close_done is kept, so the retry skips the steps already
// finished. Returns ErrNotFound or ErrNotClosable.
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

// HasPendingCloses reports whether any of the projects has a close job a
// worker could claim now.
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

// ClaimCloses hands the pending close jobs of the given projects (and the
// ones whose worker stopped renewing the lease) to a worker.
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

// claimCloses marks the claimable close jobs as processing by the worker
// (args/ph as built by ClaimCloses) and records a run change for each.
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

// scanExtra appends destinations for columns selected after runCols.
type scanExtra struct {
	sc    interface{ Scan(...any) error }
	extra []any
}

func (x scanExtra) Scan(dest ...any) error { return x.sc.Scan(append(dest, x.extra...)...) }

// RenewCloses extends the lease of the close jobs workerID still works on.
func (s *Store) RenewCloses(workerID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	args := []any{time.Now().Add(CloseLease).UnixMilli(), workerID}
	_, err := s.db.Exec(`UPDATE runs SET close_lease_until=? WHERE close_worker=? AND close_status='processing' AND id IN (`+placeholders(ids, &args)+`)`, args...)
	return err
}

// ClosingBy reports whether workerID holds the close job of a run.
func (s *Store) ClosingBy(id, workerID string) bool {
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM runs WHERE id=? AND close_worker=? AND close_status='processing'`, id, workerID).Scan(&n)
	return n > 0
}

// FinishClose records the outcome of a close job. Only the worker holding it
// may finish it: a run retried after its lease expired (close_* cleared) or a
// job re-claimed by another worker makes it return an error wrapping
// ErrNotFound and change nothing; any other error is a store failure. Notes (writes kept internal) are appended to the run state in the
// same transaction. done (the steps finished so far) is merged with the
// stored ones, so a report listing fewer steps loses none.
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

// splitDone parses the stored close_done list.
func splitDone(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// mergeDone is the union of a and b, in order, without duplicates or blanks.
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

// appendNotes adds notes to the run state's "notes" list, keeping every
// other state field as is.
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
