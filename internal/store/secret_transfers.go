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

var secretTransfersSchema = schema{ddl: `
CREATE TABLE IF NOT EXISTS secret_transfers (
  id TEXT PRIMARY KEY,
  src_worker TEXT NOT NULL,
  src_project TEXT NOT NULL,
  dst_worker TEXT NOT NULL,
  dst_project TEXT NOT NULL,
  keys_filter TEXT NOT NULL DEFAULT '[]',
  pubkey TEXT NOT NULL,
  ciphertext TEXT,
  status TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS secret_transfers_src ON secret_transfers(src_worker, status);
CREATE INDEX IF NOT EXISTS secret_transfers_dst ON secret_transfers(dst_worker, status);
`}

var ErrTooManyTransfers = errors.New("too many pending secret transfers")

type NewSecretTransfer struct {
	SrcWorker, SrcProject string
	DstWorker, DstProject string
	Keys                  []string
	Pubkey                string
	ExpiresAt             time.Time
}

const secretTransferCols = `id, src_worker, src_project, dst_worker, dst_project, keys_filter, pubkey, ciphertext, status, created_at, expires_at`

func (s *Store) scanSecretTransfer(sc scanner) (protocol.SecretTransfer, error) {
	var t protocol.SecretTransfer
	var ct sql.NullString
	var created, exp int64
	if err := sc.Scan(&t.ID, &t.SrcWorker, &t.SrcProject, &t.DstWorker, &t.DstProject, jsonCol(&t.Keys), &t.Pubkey, &ct, &t.Status, &created, &exp); err != nil {
		return t, err
	}
	t.Keys = textutil.NonNil(t.Keys)
	t.CreatedAt = time.UnixMilli(created).UTC()
	t.ExpiresAt = time.UnixMilli(exp).UTC()
	if !t.Final() && !s.now().Before(t.ExpiresAt) {
		t.Status = protocol.SecretTransferExpired
	}
	if t.Status == protocol.SecretTransferSent {
		t.Ciphertext = ct.String
	}
	return t, nil
}

func newSecretTransferID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Store) CreateSecretTransfer(n NewSecretTransfer, maxPending int) (protocol.SecretTransfer, error) {
	now := s.now().UnixMilli()
	tx, err := s.db.Begin()
	if err != nil {
		return protocol.SecretTransfer{}, err
	}
	defer tx.Rollback()
	var pending int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM secret_transfers WHERE dst_worker=? AND status='pending' AND expires_at > ?`,
		n.DstWorker, now).Scan(&pending); err != nil {
		return protocol.SecretTransfer{}, err
	}
	if pending >= maxPending {
		return protocol.SecretTransfer{}, ErrTooManyTransfers
	}
	keys, err := jsonText(textutil.NonNil(n.Keys))
	if err != nil {
		return protocol.SecretTransfer{}, err
	}
	id := newSecretTransferID()
	if _, err := tx.Exec(`INSERT INTO secret_transfers (id, src_worker, src_project, dst_worker, dst_project, keys_filter, pubkey, status, created_at, updated_at, expires_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`, id, n.SrcWorker, n.SrcProject, n.DstWorker, n.DstProject, keys, n.Pubkey,
		protocol.SecretTransferPending, now, now, n.ExpiresAt.UnixMilli()); err != nil {
		return protocol.SecretTransfer{}, err
	}
	if err := s.recordChange(tx, ChangeSecretTransfer, id); err != nil {
		return protocol.SecretTransfer{}, err
	}
	t, err := queryOne(tx, s.scanSecretTransfer, `SELECT `+secretTransferCols+` FROM secret_transfers WHERE id=?`, id)
	if err != nil {
		return t, err
	}
	return t, s.commit(tx)
}

func (s *Store) SecretTransfer(id string) (protocol.SecretTransfer, error) {
	return queryOne(s.db, s.scanSecretTransfer, `SELECT `+secretTransferCols+` FROM secret_transfers WHERE id=?`, id)
}

func (s *Store) SecretTransfers() ([]protocol.SecretTransfer, error) {
	ts, err := queryAll(s.db, s.scanSecretTransfer, `SELECT `+secretTransferCols+` FROM secret_transfers ORDER BY created_at, id`)
	return textutil.NonNil(ts), err
}

func (s *Store) PendingSecretTransfersFrom(worker string) ([]protocol.SecretTransfer, error) {
	ts, err := queryAll(s.db, s.scanSecretTransfer, `SELECT `+secretTransferCols+` FROM secret_transfers
		WHERE src_worker=? AND status='pending' AND expires_at > ? ORDER BY created_at, id`, worker, s.now().UnixMilli())
	return textutil.NonNil(ts), err
}

func (s *Store) SetSecretTransferPayload(id, ciphertext string) error {
	now := s.now().UnixMilli()
	n, err := s.execChange(ChangeSecretTransfer, id, `UPDATE secret_transfers SET status='sent', ciphertext=?, updated_at=?
		WHERE id=? AND status='pending' AND expires_at > ?`, ciphertext, now, id, now)
	if err == nil && n == 0 {
		return ErrConflict
	}
	return err
}

func (s *Store) FinishSecretTransfer(id, status string, from ...string) error {
	now := s.now().UnixMilli()
	n, err := s.execChange(ChangeSecretTransfer, id, `UPDATE secret_transfers SET status=?, ciphertext=NULL, updated_at=?
		WHERE id=? AND expires_at > ? AND `+in("status", from...), status, now, id, now)
	if err == nil && n == 0 {
		return missingOr(s.db, "secret_transfers", id, ErrConflict)
	}
	return err
}

func (s *Store) ExpireSecretTransfers() (int, error) {
	now := s.now().UnixMilli()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	ids, err := updateReturningIDs(tx, `UPDATE secret_transfers SET status='expired', ciphertext=NULL, updated_at=?
		WHERE status IN ('pending','sent') AND expires_at <= ?`, now, now)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	if err := s.recordChanges(tx, ChangeSecretTransfer, ids); err != nil {
		return 0, err
	}
	return len(ids), s.commit(tx)
}

func (s *Store) PruneSecretTransfers(maxAge time.Duration) (int64, error) {
	cut := s.now().Add(-maxAge).UnixMilli()
	return exec(s.db, `DELETE FROM secret_transfers WHERE status NOT IN ('pending','sent') AND updated_at < ?`, cut)
}
