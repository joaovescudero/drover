package store

import (
	"database/sql"
	"errors"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/textutil"
)

var remoteLoginsSchema = schema{ddl: `
CREATE TABLE IF NOT EXISTS remote_logins (
  id TEXT PRIMARY KEY,
  worker_id TEXT NOT NULL,
  project TEXT NOT NULL,
  mode TEXT NOT NULL,
  status TEXT NOT NULL,
  url TEXT,
  code TEXT,
  error TEXT,
  warning TEXT,
  expires_at INTEGER NOT NULL,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS remote_logins_worker ON remote_logins(worker_id, project, status);
CREATE UNIQUE INDEX IF NOT EXISTS remote_logins_active ON remote_logins(worker_id, project)
  WHERE status IN ('pending','starting','awaiting_code','verifying');
`}

const createLoginAttempts = 3

type ActiveLoginError struct{ ID string }

func (e *ActiveLoginError) Error() string { return "a remote login is already active: " + e.ID }

var loginActiveStatuses = []string{protocol.LoginPending, protocol.LoginStarting, protocol.LoginAwaitingCode, protocol.LoginVerifying}

const loginCols = `id, worker_id, project, mode, status, url, error, warning, expires_at, created_at, updated_at`

func (s *Store) loginLive(now int64) (string, []any) {
	return `expires_at > ? AND NOT (status='pending' AND created_at <= ?)`, []any{now, now - protocol.LoginClaimTimeout.Milliseconds()}
}

func (s *Store) scanLogin(sc scanner) (protocol.RemoteLogin, error) {
	var l protocol.RemoteLogin
	var url, errMsg, warn sql.NullString
	var exp, created, updated int64
	if err := sc.Scan(&l.ID, &l.Worker, &l.Project, &l.Mode, &l.Status, &url, &errMsg, &warn, &exp, &created, &updated); err != nil {
		return l, err
	}
	l.URL, l.Error, l.Warning = url.String, errMsg.String, warn.String
	l.ExpiresAt = time.UnixMilli(exp).UTC()
	l.CreatedAt = time.UnixMilli(created).UTC()
	l.UpdatedAt = time.UnixMilli(updated).UTC()
	now := s.now()
	if !l.Final() && (!now.Before(l.ExpiresAt) || (l.Status == protocol.LoginPending && !now.Before(l.CreatedAt.Add(protocol.LoginClaimTimeout)))) {
		l.Status = protocol.LoginExpired
	}
	return l, nil
}

func (s *Store) activeLogin(db queryer, worker, project string) (string, error) {
	now := s.now().UnixMilli()
	live, args := s.loginLive(now)
	id, err := queryOne(db, scanString, `SELECT id FROM remote_logins WHERE worker_id=? AND project=? AND `+in("status", loginActiveStatuses...)+` AND `+live,
		append([]any{worker, project}, args...)...)
	if errors.Is(err, ErrNotFound) {
		return "", nil
	}
	return id, err
}

func (s *Store) CreateLogin(worker, project, mode string) (protocol.RemoteLogin, error) {
	for attempt := 1; ; attempt++ {
		l, err := s.insertLogin(worker, project, mode)
		if !isUnique(err) || attempt == createLoginAttempts {
			return l, err
		}
		id, lerr := s.activeLogin(s.db, worker, project)
		if lerr != nil {
			return l, lerr
		}
		if id != "" {
			return l, &ActiveLoginError{ID: id}
		}
	}
}

func (s *Store) insertLogin(worker, project, mode string) (protocol.RemoteLogin, error) {
	now := s.now().UnixMilli()
	tx, err := s.db.Begin()
	if err != nil {
		return protocol.RemoteLogin{}, err
	}
	defer tx.Rollback()
	if id, err := s.activeLogin(tx, worker, project); err != nil {
		return protocol.RemoteLogin{}, err
	} else if id != "" {
		return protocol.RemoteLogin{}, &ActiveLoginError{ID: id}
	}
	ids, err := updateReturningIDs(tx, `UPDATE remote_logins SET status='expired', code=NULL, updated_at=?
		WHERE worker_id=? AND project=? AND `+in("status", loginActiveStatuses...), now, worker, project)
	if err != nil {
		return protocol.RemoteLogin{}, err
	}
	if err := s.recordChanges(tx, ChangeRemoteLogin, ids); err != nil {
		return protocol.RemoteLogin{}, err
	}
	id := newSecretTransferID()
	if _, err := tx.Exec(`INSERT INTO remote_logins (id, worker_id, project, mode, status, expires_at, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?)`, id, worker, project, mode, protocol.LoginPending, now+protocol.LoginTimeout.Milliseconds(), now, now); err != nil {
		return protocol.RemoteLogin{}, err
	}
	if err := s.recordChange(tx, ChangeRemoteLogin, id); err != nil {
		return protocol.RemoteLogin{}, err
	}
	l, err := queryOne(tx, s.scanLogin, `SELECT `+loginCols+` FROM remote_logins WHERE id=?`, id)
	if err != nil {
		return l, err
	}
	return l, s.commit(tx)
}

func (s *Store) Login(id string) (protocol.RemoteLogin, error) {
	return queryOne(s.db, s.scanLogin, `SELECT `+loginCols+` FROM remote_logins WHERE id=?`, id)
}

func (s *Store) Logins(worker, project string) ([]protocol.RemoteLogin, error) {
	q := `SELECT ` + loginCols + ` FROM remote_logins WHERE 1=1`
	var args []any
	if worker != "" {
		q += ` AND worker_id=?`
		args = append(args, worker)
	}
	if project != "" {
		q += ` AND project=?`
		args = append(args, project)
	}
	ls, err := queryAll(s.db, s.scanLogin, q+` ORDER BY created_at DESC, id`, args...)
	return textutil.NonNil(ls), err
}

func (s *Store) PendingLogins(worker string) ([]protocol.RemoteLogin, error) {
	live, args := s.loginLive(s.now().UnixMilli())
	return queryAll(s.db, s.scanLogin, `SELECT `+loginCols+` FROM remote_logins WHERE worker_id=? AND status='pending' AND `+live+
		` ORDER BY created_at, id`, append([]any{worker}, args...)...)
}

func (s *Store) moveLogin(id, set string, setArgs []any, from ...string) error {
	now := s.now().UnixMilli()
	live, args := s.loginLive(now)
	q := `UPDATE remote_logins SET ` + set + `, updated_at=? WHERE id=? AND ` + in("status", from...) + ` AND ` + live
	n, err := s.execChange(ChangeRemoteLogin, id, q, append(append(setArgs, now, id), args...)...)
	if err == nil && n == 0 {
		return missingOr(s.db, "remote_logins", id, ErrConflict)
	}
	return err
}

func (s *Store) ClaimLogin(id string) error {
	return s.moveLogin(id, `status='starting'`, nil, protocol.LoginPending)
}

func (s *Store) SetLoginURL(id, url string) error {
	return s.moveLogin(id, `status='awaiting_code', url=?`, []any{url}, protocol.LoginStarting)
}

func (s *Store) SetLoginCode(id, code string) error {
	now := s.now().UnixMilli()
	live, args := s.loginLive(now)
	res, err := s.db.Exec(`UPDATE remote_logins SET code=?, updated_at=? WHERE id=? AND status='awaiting_code' AND `+live,
		append([]any{code, now, id}, args...)...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return missingOr(s.db, "remote_logins", id, ErrConflict)
	}
	s.notify()
	return nil
}

func (s *Store) TakeLoginCode(id string) (protocol.RemoteLogin, string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return protocol.RemoteLogin{}, "", err
	}
	defer tx.Rollback()
	now := s.now().UnixMilli()
	live, args := s.loginLive(now)
	var code sql.NullString
	err = tx.QueryRow(`SELECT code FROM remote_logins WHERE id=? AND status='awaiting_code' AND `+live, append([]any{id}, args...)...).Scan(&code)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return protocol.RemoteLogin{}, "", err
	}
	if code.Valid {
		n, err := exec(tx, `UPDATE remote_logins SET status='verifying', code=NULL, updated_at=? WHERE id=? AND status='awaiting_code' AND code=?`,
			now, id, code.String)
		if err != nil {
			return protocol.RemoteLogin{}, "", err
		}
		if n == 0 {
			code = sql.NullString{}
		}
	}
	if code.Valid {
		if err := s.recordChange(tx, ChangeRemoteLogin, id); err != nil {
			return protocol.RemoteLogin{}, "", err
		}
	}
	l, err := queryOne(tx, s.scanLogin, `SELECT `+loginCols+` FROM remote_logins WHERE id=?`, id)
	if err != nil {
		return l, "", err
	}
	if !code.Valid {
		return l, "", nil
	}
	return l, code.String, s.commit(tx)
}

func (s *Store) FinishLogin(id string, ok bool, errMsg, warning string) error {
	status := protocol.LoginFailed
	if ok {
		status = protocol.LoginSucceeded
	}
	return s.moveLogin(id, `status=?, code=NULL, error=NULLIF(?, ''), warning=NULLIF(?, '')`, []any{status, errMsg, warning},
		protocol.LoginStarting, protocol.LoginAwaitingCode, protocol.LoginVerifying)
}

func (s *Store) CancelLogin(id string) error {
	return s.moveLogin(id, `status='cancelled', code=NULL`, nil, loginActiveStatuses...)
}

func (s *Store) ExpireLogins() (int, error) {
	now := s.now().UnixMilli()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	ids, err := updateReturningIDs(tx, `UPDATE remote_logins SET status='expired', code=NULL, updated_at=?
		WHERE `+in("status", loginActiveStatuses...)+` AND (expires_at <= ? OR (status='pending' AND created_at <= ?))`,
		now, now, now-protocol.LoginClaimTimeout.Milliseconds())
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	if err := s.recordChanges(tx, ChangeRemoteLogin, ids); err != nil {
		return 0, err
	}
	return len(ids), s.commit(tx)
}

func (s *Store) DeleteOldLogins(maxAge time.Duration) (int64, error) {
	cut := s.now().Add(-maxAge).UnixMilli()
	return exec(s.db, `DELETE FROM remote_logins WHERE NOT `+in("status", loginActiveStatuses...)+` AND updated_at < ?`, cut)
}
