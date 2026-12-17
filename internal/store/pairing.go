package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/textutil"
)

var pairingSchema = schema{ddl: `
CREATE TABLE IF NOT EXISTS worker_pairings (
  id TEXT PRIMARY KEY,
  code_hash TEXT NOT NULL UNIQUE,
  worker_id TEXT NOT NULL,
  projects TEXT NOT NULL,
  expires_at INTEGER NOT NULL,
  attempts INTEGER NOT NULL DEFAULT 0,
  used_at INTEGER,
  used_hostname TEXT NOT NULL DEFAULT '',
  used_os TEXT NOT NULL DEFAULT '',
  used_arch TEXT NOT NULL DEFAULT '',
  cancelled_at INTEGER,
  expired_at INTEGER,
  created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS worker_pairings_worker ON worker_pairings(worker_id);
CREATE TABLE IF NOT EXISTS worker_tokens (
  worker_id TEXT PRIMARY KEY,
  token_hash TEXT NOT NULL UNIQUE,
  created_at INTEGER NOT NULL,
  revoked_at INTEGER
);
`}

const MaxPairingAttempts = 5

var ErrInvalidPairing = errors.New("invalid or expired pairing code")

var ErrCodeInUse = errors.New("pairing code already in use")

type NewPairing struct {
	CodeHash  string
	WorkerID  string
	Projects  []string
	ExpiresAt time.Time
}

type PairRedeem struct {
	Hostname, OS, Arch string
	TokenHash          string
}

type PairedWorker struct {
	ID      string
	Revoked bool
}

const pendingPairing = `used_at IS NULL AND cancelled_at IS NULL AND expired_at IS NULL AND expires_at > ? AND attempts < ?`

const pairingCols = `id, worker_id, projects, expires_at, attempts, used_at, cancelled_at, expired_at, created_at`

func (s *Store) scanPairing(sc scanner) (protocol.PairingInfo, error) {
	var p protocol.PairingInfo
	var exp, created int64
	var used, cancelled, expired sql.NullInt64
	if err := sc.Scan(&p.ID, &p.WorkerID, jsonCol(&p.Projects), &exp, &p.Attempts, &used, &cancelled, &expired, &created); err != nil {
		return p, err
	}
	p.Projects = textutil.NonNil(p.Projects)
	p.ExpiresAt = time.UnixMilli(exp).UTC()
	p.CreatedAt = time.UnixMilli(created).UTC()
	switch {
	case used.Valid:
		t := time.UnixMilli(used.Int64).UTC()
		p.UsedAt = &t
		p.Status = protocol.PairingUsed
	case cancelled.Valid:
		p.Status = protocol.PairingCancelled
	case expired.Valid, !s.now().Before(p.ExpiresAt), p.Attempts >= MaxPairingAttempts:
		p.Status = protocol.PairingExpired
	default:
		p.Status = protocol.PairingPending
	}
	return p, nil
}

func newPairingID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func activeToken(q queryer, workerID string) (bool, error) {
	var one int
	err := q.QueryRow(`SELECT 1 FROM worker_tokens WHERE worker_id=? AND revoked_at IS NULL`, workerID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) CreatePairing(np NewPairing) (protocol.PairingInfo, error) {
	now := s.now()
	tx, err := s.db.Begin()
	if err != nil {
		return protocol.PairingInfo{}, err
	}
	defer tx.Rollback()
	if active, err := activeToken(tx, np.WorkerID); err != nil || active {
		return protocol.PairingInfo{}, errors.Join(err, conflictIf(active))
	}
	var one int
	err = tx.QueryRow(`SELECT 1 FROM worker_pairings WHERE worker_id=? AND `+pendingPairing+` LIMIT 1`,
		np.WorkerID, now.UnixMilli(), MaxPairingAttempts).Scan(&one)
	if err == nil {
		return protocol.PairingInfo{}, ErrConflict
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return protocol.PairingInfo{}, err
	}
	projects, err := jsonText(textutil.NonNil(np.Projects))
	if err != nil {
		return protocol.PairingInfo{}, err
	}
	id := newPairingID()
	if _, err := tx.Exec(`INSERT INTO worker_pairings (id, code_hash, worker_id, projects, expires_at, created_at) VALUES (?,?,?,?,?,?)`,
		id, np.CodeHash, np.WorkerID, projects, np.ExpiresAt.UnixMilli(), now.UnixMilli()); err != nil {
		if isUnique(err) {
			return protocol.PairingInfo{}, ErrCodeInUse
		}
		return protocol.PairingInfo{}, err
	}
	if err := s.recordChange(tx, ChangePairing, id); err != nil {
		return protocol.PairingInfo{}, err
	}
	p, err := queryOne(tx, s.scanPairing, `SELECT `+pairingCols+` FROM worker_pairings WHERE id=?`, id)
	if err != nil {
		return p, err
	}
	return p, s.commit(tx)
}

func conflictIf(b bool) error {
	if b {
		return ErrConflict
	}
	return nil
}

func (s *Store) Pairing(id string) (protocol.PairingInfo, error) {
	return queryOne(s.db, s.scanPairing, `SELECT `+pairingCols+` FROM worker_pairings WHERE id=?`, id)
}

func (s *Store) Pairings() ([]protocol.PairingInfo, error) {
	ps, err := queryAll(s.db, s.scanPairing, `SELECT `+pairingCols+` FROM worker_pairings WHERE `+pendingPairing+` ORDER BY created_at, id`,
		s.now().UnixMilli(), MaxPairingAttempts)
	return textutil.NonNil(ps), err
}

func (s *Store) CancelPairing(id string) error {
	n, err := s.execChange(ChangePairing, id, `UPDATE worker_pairings SET cancelled_at=? WHERE id=? AND `+pendingPairing,
		s.now().UnixMilli(), id, s.now().UnixMilli(), MaxPairingAttempts)
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

func (s *Store) RedeemPairing(codeHash string, r PairRedeem, taken func(workerID string) bool) (protocol.PairingInfo, error) {
	now := s.now().UnixMilli()
	tx, err := s.db.Begin()
	if err != nil {
		return protocol.PairingInfo{}, err
	}
	defer tx.Rollback()
	p, err := queryOne(tx, s.scanPairing, `SELECT `+pairingCols+` FROM worker_pairings WHERE code_hash=?`, codeHash)
	if errors.Is(err, ErrNotFound) {
		if _, err := tx.Exec(`UPDATE worker_pairings SET attempts=attempts+1 WHERE `+pendingPairing, now, MaxPairingAttempts); err != nil {
			return p, err
		}
		if err := tx.Commit(); err != nil {
			return p, err
		}
		return p, ErrInvalidPairing
	}
	if err != nil {
		return p, err
	}
	if p.Status != protocol.PairingPending || taken(p.WorkerID) {
		return p, ErrInvalidPairing
	}
	if active, err := activeToken(tx, p.WorkerID); err != nil || active {
		return p, errors.Join(err, invalidIf(active))
	}
	res, err := tx.Exec(`UPDATE worker_pairings SET used_at=?, used_hostname=?, used_os=?, used_arch=? WHERE id=? AND `+pendingPairing,
		now, r.Hostname, r.OS, r.Arch, p.ID, now, MaxPairingAttempts)
	if err != nil {
		return p, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return p, err
	} else if n != 1 {
		return p, ErrInvalidPairing
	}
	if _, err := tx.Exec(`INSERT INTO worker_tokens (worker_id, token_hash, created_at) VALUES (?,?,?)
		ON CONFLICT(worker_id) DO UPDATE SET token_hash=excluded.token_hash, created_at=excluded.created_at, revoked_at=NULL`,
		p.WorkerID, r.TokenHash, now); err != nil {
		return p, err
	}
	if err := s.recordChange(tx, ChangePairing, p.ID); err != nil {
		return p, err
	}
	if err := s.recordChange(tx, ChangeWorker, p.WorkerID); err != nil {
		return p, err
	}
	t := time.UnixMilli(now).UTC()
	p.UsedAt, p.Status = &t, protocol.PairingUsed
	return p, s.commit(tx)
}

func invalidIf(b bool) error {
	if b {
		return ErrInvalidPairing
	}
	return nil
}

func (s *Store) PairedTokens() (map[string]string, error) {
	type row struct{ hash, id string }
	rows, err := queryAll(s.db, func(sc scanner) (row, error) {
		var r row
		return r, sc.Scan(&r.hash, &r.id)
	}, `SELECT token_hash, worker_id FROM worker_tokens WHERE revoked_at IS NULL`)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for _, r := range rows {
		out[r.hash] = r.id
	}
	return out, nil
}

func (s *Store) PairedWorkers() ([]PairedWorker, error) {
	return queryAll(s.db, func(sc scanner) (PairedWorker, error) {
		var w PairedWorker
		return w, sc.Scan(&w.ID, &w.Revoked)
	}, `SELECT worker_id, revoked_at IS NOT NULL FROM worker_tokens ORDER BY worker_id`)
}

func (s *Store) RevokeWorkerToken(id string) error {
	n, err := s.execChange(ChangeWorker, id, `UPDATE worker_tokens SET revoked_at=? WHERE worker_id=? AND revoked_at IS NULL`, s.now().UnixMilli(), id)
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

func (s *Store) ExpirePairings() (int, error) {
	now := s.now().UnixMilli()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	ids, err := updateReturningIDs(tx, `UPDATE worker_pairings SET expired_at=?
		WHERE used_at IS NULL AND cancelled_at IS NULL AND expired_at IS NULL AND (expires_at <= ? OR attempts >= ?)`,
		now, now, MaxPairingAttempts)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	if err := s.recordChanges(tx, ChangePairing, ids); err != nil {
		return 0, err
	}
	return len(ids), s.commit(tx)
}

func (s *Store) PrunePairings(maxAge time.Duration) (int64, error) {
	cut := s.now().Add(-maxAge).UnixMilli()
	return exec(s.db, `DELETE FROM worker_pairings WHERE COALESCE(used_at, cancelled_at, expired_at) < ?`, cut)
}
