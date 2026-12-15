package store

import (
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

// device_tokens holds the APNs tokens of the iOS/macOS apps: device tokens,
// Live Activity update tokens (bound to a run) and push-to-start tokens. The
// token (lowercase hex) is the identity: registering it again with another
// kind overwrites the row. No FK to runs: runs are never deleted, and
// DeleteFinishedLiveActivities also drops tokens of runs that do not exist.
const deviceSchema = `
CREATE TABLE IF NOT EXISTS device_tokens (
  token TEXT PRIMARY KEY,
  platform TEXT NOT NULL,
  environment TEXT NOT NULL,
  bundle_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  run_id TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  last_seen_at INTEGER NOT NULL,
  last_registered_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS device_tokens_kind_run ON device_tokens(kind, run_id);
CREATE INDEX IF NOT EXISTS device_tokens_last_seen ON device_tokens(last_seen_at);
`

// Device is one registered push token.
type Device struct {
	Token, Platform, Environment, BundleID, Kind, RunID string
	CreatedAt, LastSeenAt, LastRegisteredAt             time.Time
}

// UpsertDevice registers a token, or refreshes it: every field but
// created_at is replaced and last_seen_at/last_registered_at become now.
func (s *Store) UpsertDevice(d Device, now time.Time) error {
	_, err := s.ReplaceDevice(d, "", now)
	return err
}

// ReplaceDevice is UpsertDevice that, in the same transaction, deletes
// previous when it is the Live Activity token of the same run (the app got a
// new token for the same activity). The new row inherits its created_at, the
// start of the activity's 8 h limit. It reports whether previous was deleted.
func (s *Store) ReplaceDevice(d Device, previous string, now time.Time) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	tok, prev := strings.ToLower(d.Token), strings.ToLower(previous)
	created := now.UnixMilli()
	replaced := false
	if prev != "" && prev != tok && d.Kind == protocol.DeviceKindLiveActivity {
		var c int64
		err := tx.QueryRow(`DELETE FROM device_tokens WHERE token=? AND kind=? AND run_id=? RETURNING created_at`,
			prev, protocol.DeviceKindLiveActivity, d.RunID).Scan(&c)
		switch {
		case err == nil:
			created, replaced = min(created, c), true
		case !errors.Is(err, sql.ErrNoRows):
			return false, err
		}
	}
	ms := now.UnixMilli()
	// created_at only goes back: an inherited one, never a newer one.
	if _, err := tx.Exec(`INSERT INTO device_tokens (token, platform, environment, bundle_id, kind, run_id, created_at, last_seen_at, last_registered_at)
		VALUES (?,?,?,?,?,?,?,?,?)
		ON CONFLICT(token) DO UPDATE SET platform=excluded.platform, environment=excluded.environment,
		  bundle_id=excluded.bundle_id, kind=excluded.kind, run_id=excluded.run_id,
		  created_at=MIN(device_tokens.created_at, excluded.created_at),
		  last_seen_at=excluded.last_seen_at, last_registered_at=excluded.last_registered_at`,
		tok, d.Platform, d.Environment, d.BundleID, d.Kind, d.RunID, created, ms, ms); err != nil {
		return false, err
	}
	return replaced, tx.Commit()
}

// DeleteDevice removes a token. It reports whether a row was deleted.
func (s *Store) DeleteDevice(token string) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM device_tokens WHERE token=?`, strings.ToLower(token))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// DeleteDeviceIfStale removes a token APNs rejected (410) at ts, unless it
// was registered again at or after ts.
func (s *Store) DeleteDeviceIfStale(token string, ts time.Time) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM device_tokens WHERE token=? AND last_registered_at < ?`,
		strings.ToLower(token), ts.UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SweepStaleDevices removes tokens (of any kind) not seen since before.
func (s *Store) SweepStaleDevices(before time.Time) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM device_tokens WHERE last_seen_at < ?`, before.UnixMilli())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteFinishedLiveActivities removes Live Activity tokens whose run ended
// (terminal status, last updated before `before`) or no longer exists.
func (s *Store) DeleteFinishedLiveActivities(before time.Time) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM device_tokens WHERE kind=? AND (
		  run_id NOT IN (SELECT id FROM runs)
		  OR run_id IN (SELECT id FROM runs WHERE status IN (?,?,?) AND updated_at < ?))`,
		protocol.DeviceKindLiveActivity,
		protocol.StatusSucceeded, protocol.StatusFailed, protocol.StatusCancelled, before.UnixMilli())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ListDevices lists the tokens of a kind (” = all), oldest first.
func (s *Store) ListDevices(kind string) ([]Device, error) {
	return s.queryDevices(`WHERE ?='' OR kind=?`, kind, kind)
}

// ListLiveActivitiesCreatedBefore lists the Live Activity tokens created
// before t (created_at is inherited across token changes), oldest first.
func (s *Store) ListLiveActivitiesCreatedBefore(t time.Time) ([]Device, error) {
	return s.queryDevices(`WHERE kind=? AND created_at < ?`, protocol.DeviceKindLiveActivity, t.UnixMilli())
}

func (s *Store) queryDevices(where string, args ...any) ([]Device, error) {
	rows, err := s.db.Query(`SELECT token, platform, environment, bundle_id, kind, run_id, created_at, last_seen_at, last_registered_at
		FROM device_tokens `+where+` ORDER BY created_at, token`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Device
	for rows.Next() {
		var d Device
		var created, seen, registered int64
		if err := rows.Scan(&d.Token, &d.Platform, &d.Environment, &d.BundleID, &d.Kind, &d.RunID, &created, &seen, &registered); err != nil {
			return nil, err
		}
		d.CreatedAt, d.LastSeenAt, d.LastRegisteredAt = time.UnixMilli(created), time.UnixMilli(seen), time.UnixMilli(registered)
		out = append(out, d)
	}
	return out, rows.Err()
}
