package store

import (
	"errors"
	"fmt"
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

const (
	RunLease    = 2 * time.Minute
	RunSticky   = 15 * time.Minute
	CycleLease  = 2 * time.Minute
	closeLease  = 5 * time.Minute
	ingestLease = 5 * time.Minute
)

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
	now := s.now()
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
	args := []any{s.now().Add(leaseFor).UnixMilli(), workerID}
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
		args = []any{goos, "requires " + model.OSName(goos) + " worker", s.now().UnixMilli(), id, workerID}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	n, err := exec(tx, q, args...)
	if err != nil {
		return err
	}
	if n == 0 {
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
	args := []any{s.now().Add(leaseFor).UnixMilli(), s.now().UnixMilli(), workerID}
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
	now := s.now().UnixMilli()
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
