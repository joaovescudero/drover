package store

import (
	"database/sql"
	"errors"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

var pingSchema = schema{ddl: `
CREATE TABLE IF NOT EXISTS usage_pings (
  subscription_id TEXT NOT NULL,
  slot TEXT NOT NULL,
  project TEXT NOT NULL DEFAULT '',
  worker_id TEXT NOT NULL DEFAULT '',
  at INTEGER NOT NULL,
  result TEXT NOT NULL,
  detail TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (subscription_id, slot)
);
CREATE INDEX IF NOT EXISTS usage_pings_at ON usage_pings(subscription_id, at);
CREATE TABLE IF NOT EXISTS usage_ping_requests (
  project TEXT PRIMARY KEY,
  requested_at INTEGER NOT NULL
);
`}

type PingRecord struct {
	Subscription, Slot, Project, WorkerID string
	At                                    time.Time
	Result, Detail                        string
}

func (s *Store) ClaimPingSlot(r PingRecord) (bool, error) {
	res, err := s.db.Exec(`INSERT OR IGNORE INTO usage_pings (subscription_id, slot, project, worker_id, at, result, detail)
		VALUES (?,?,?,?,?,?,?)`, r.Subscription, r.Slot, r.Project, r.WorkerID, r.At.UnixMilli(), r.Result, r.Detail)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *Store) SetPingSlot(sub, slot, result, detail string, at time.Time) error {
	_, err := s.db.Exec(`UPDATE usage_pings SET result=?, detail=?, at=? WHERE subscription_id=? AND slot=?`,
		result, detail, at.UnixMilli(), sub, slot)
	return err
}

func (s *Store) FinishPings(sub, project string, r protocol.PingResult) (int64, error) {
	at := r.At
	if at.IsZero() {
		at = s.now()
	}
	res, err := s.db.Exec(`UPDATE usage_pings SET result=?, detail=?, at=? WHERE subscription_id=? AND project=? AND result=?`,
		r.Result, r.Detail, at.UnixMilli(), sub, project, protocol.PingSent)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Store) LastPing(sub string) (*PingRecord, error) {
	r := PingRecord{Subscription: sub}
	var at int64
	err := s.db.QueryRow(`SELECT slot, project, worker_id, at, result, detail FROM usage_pings
		WHERE subscription_id=? ORDER BY at DESC LIMIT 1`, sub).Scan(&r.Slot, &r.Project, &r.WorkerID, &at, &r.Result, &r.Detail)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.At = time.UnixMilli(at).UTC()
	return &r, nil
}

func (s *Store) RequestPing(project string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO usage_ping_requests (project, requested_at) VALUES (?,?)
		ON CONFLICT(project) DO UPDATE SET requested_at=excluded.requested_at`, project, at.UnixMilli())
	return err
}

func (s *Store) TakePingRequest(project string) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM usage_ping_requests WHERE project=?`, project)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *Store) PingRequested(project string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM usage_ping_requests WHERE project=?`, project).Scan(&n)
	return n > 0, err
}
