package store

import (
	"errors"
	"fmt"
	"strings"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

var ErrNotClosable = errors.New("run not closable")

var ErrCloseInProgress = errors.New("close in progress")

const clearCloseSQL = `closed_at=0, close_status='', close_comment='', close_pr=0, close_error='', close_lease_until=0, close_worker='', close_done=''`

var closeClaimable = `(close_status=` + lit(protocol.ClosePending) + ` OR (close_status=` + lit(protocol.CloseProcessing) + ` AND close_lease_until < ?))`

func (s *Store) CloseRun(id, comment string, closePR, taskExternal bool) error {
	now := s.Now().UnixMilli()
	n, err := s.execChange(ChangeRun, id, `UPDATE runs SET closed_at=?, close_comment=?,
		close_pr=CASE WHEN ? AND pr_url<>'' THEN 1 ELSE 0 END,
		close_status=CASE WHEN ? OR (? AND pr_url<>'') THEN `+lit(protocol.ClosePending)+` ELSE `+lit(protocol.CloseSkipped)+` END,
		close_error='', close_lease_until=0, close_worker='', close_done='', updated_at=?
		WHERE id=? AND status=`+lit(model.StatusFailed)+` AND closed_at=0`,
		now, comment, closePR, taskExternal, closePR, now, id)
	if err != nil {
		return err
	}
	if n == 0 {
		return missingOr(s.db, "runs", id, ErrNotClosable)
	}
	return nil
}

func (s *Store) RetryClose(id string) error {
	n, err := s.execChange(ChangeRun, id, `UPDATE runs SET close_status=`+lit(protocol.ClosePending)+`, close_error='', close_lease_until=0, close_worker='', updated_at=?
		WHERE id=? AND status=`+lit(model.StatusFailed)+` AND closed_at>0 AND close_status=`+lit(protocol.CloseFailed), s.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	if n == 0 {
		return missingOr(s.db, "runs", id, ErrNotClosable)
	}
	return nil
}

func (s *Store) HasPendingCloses(projects []string) (bool, error) {
	if len(projects) == 0 {
		return false, nil
	}
	var args []any
	q := `SELECT COUNT(*) FROM runs WHERE project IN (` + placeholders(projects, &args) + `) AND closed_at>0 AND ` + closeClaimable
	var n int
	err := s.db.QueryRow(q, append(args, s.Now().UnixMilli())...).Scan(&n)
	return n > 0, err
}

func (s *Store) ClaimCloses(workerID string, projects []string) ([]*protocol.CloseJob, error) {
	if len(projects) == 0 {
		return nil, nil
	}
	if err := s.claimCloses(workerID, projects); err != nil {
		return nil, err
	}
	return queryAll(s.db, func(sc scanner) (*protocol.CloseJob, error) {
		var closePR bool
		var done string
		r, err := scanRun(scanExtra{sc, []any{&closePR, &done}})
		if err != nil {
			return nil, err
		}
		return &protocol.CloseJob{Run: r, ClosePR: closePR, Done: splitDone(done)}, nil
	}, `SELECT `+runCols+`, close_pr, close_done FROM runs WHERE close_status=`+lit(protocol.CloseProcessing)+` AND close_worker=? ORDER BY closed_at`, workerID)
}

func (s *Store) claimCloses(workerID string, projects []string) error {
	now := s.Now()
	args := []any{workerID, now.Add(closeLease).UnixMilli()}
	ph := placeholders(projects, &args)
	args = append(args, now.UnixMilli())
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ids, err := updateReturningIDs(tx, `UPDATE runs SET close_status=`+lit(protocol.CloseProcessing)+`, close_worker=?, close_lease_until=?
		WHERE project IN (`+ph+`) AND status=`+lit(model.StatusFailed)+` AND closed_at>0 AND `+closeClaimable, args...)
	if err != nil || len(ids) == 0 {
		return err
	}
	if err := s.recordChanges(tx, ChangeRun, ids); err != nil {
		return err
	}
	return s.commit(tx)
}

type scanExtra struct {
	sc    scanner
	extra []any
}

func (x scanExtra) Scan(dest ...any) error { return x.sc.Scan(append(dest, x.extra...)...) }

var closeHeldBy = `id=? AND close_worker=? AND close_status=` + lit(protocol.CloseProcessing)

func (s *Store) RenewCloses(workerID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	args := []any{s.Now().Add(closeLease).UnixMilli(), workerID}
	_, err := s.db.Exec(`UPDATE runs SET close_lease_until=? WHERE close_worker=? AND close_status=`+lit(protocol.CloseProcessing)+`
		AND id IN (`+placeholders(ids, &args)+`)`, args...)
	return err
}

func (s *Store) ClosingBy(id, workerID string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM runs WHERE `+closeHeldBy, id, workerID).Scan(&n)
	return n > 0, err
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
	claimed := closeHeldBy + ` AND closed_at>0`
	notClaimed := fmt.Errorf("close of run %s not claimed by %s: %w", id, workerID, ErrNotFound)
	stored, err := queryOne(tx, scanString, `SELECT close_done FROM runs WHERE `+claimed, id, workerID)
	if errors.Is(err, ErrNotFound) {
		return notClaimed
	}
	if err != nil {
		return err
	}
	merged := strings.Join(mergeDone(splitDone(stored), done), ",")
	res, err := tx.Exec(`UPDATE runs SET close_status=?, close_error=?, close_done=?, close_lease_until=0, updated_at=?
		WHERE `+claimed,
		status, errMsg, merged, s.Now().UnixMilli(), id, workerID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return notClaimed
	}
	if len(notes) > 0 {
		if err := appendNotes(tx, id, notes); err != nil {
			return err
		}
	}
	if err := s.recordChange(tx, ChangeRun, id); err != nil {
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
	out, err := protocol.AppendRunNotes([]byte(raw), notes)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE runs SET state=? WHERE id=?`, string(out), id)
	return err
}
