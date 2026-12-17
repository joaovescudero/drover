package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

const (
	workerSettings  = "worker_settings"
	projectSettings = "project_settings"
)

func getSettings[T any](db queryer, table, id string) (T, error) {
	var v T
	data, err := queryOne(db, scanString, `SELECT data FROM `+table+` WHERE id=?`, id)
	if errors.Is(err, ErrNotFound) {
		return v, nil
	}
	if err != nil {
		return v, err
	}
	return v, json.Unmarshal([]byte(data), &v)
}

func allSettings[T any](db queryer, table string) (map[string]T, error) {
	type row struct{ id, data string }
	rows, err := queryAll(db, func(sc scanner) (row, error) {
		var r row
		return r, sc.Scan(&r.id, &r.data)
	}, `SELECT id, data FROM `+table)
	if err != nil {
		return nil, err
	}
	out := make(map[string]T, len(rows))
	for _, r := range rows {
		var v T
		if err := json.Unmarshal([]byte(r.data), &v); err != nil {
			return nil, fmt.Errorf("%s %s: %w", table, r.id, err)
		}
		out[r.id] = v
	}
	return out, nil
}

func (s *Store) writeSettings(table, kind, id string, v any) error {
	q, args := `DELETE FROM `+table+` WHERE id=?`, []any{id}
	if v != nil {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		q = `INSERT INTO ` + table + ` (id, data, updated_at) VALUES (?,?,?)
			ON CONFLICT(id) DO UPDATE SET data=excluded.data, updated_at=excluded.updated_at`
		args = []any{id, string(b), s.now().UnixMilli()}
	}
	if kind == "" {
		_, err := s.db.Exec(q, args...)
		return err
	}
	_, err := s.execChange(kind, id, q, args...)
	return err
}

func (s *Store) newSettingsVersion() (string, time.Time) {
	now := s.now().UTC()
	return strconv.FormatInt(now.UnixNano(), 36), now
}

var settingsSchema = schema{ddl: `
CREATE TABLE IF NOT EXISTS worker_settings (
  id TEXT PRIMARY KEY,
  data TEXT NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS project_settings (
  id TEXT PRIMARY KEY,
  data TEXT NOT NULL,
  updated_at INTEGER NOT NULL
);
`}

func (s *Store) WorkerSettings(id string) (protocol.WorkerSettings, error) {
	return getSettings[protocol.WorkerSettings](s.db, workerSettings, id)
}

func (s *Store) SetWorkerSettings(id string, ws protocol.WorkerSettings) (protocol.WorkerSettings, error) {
	ws.Version, ws.UpdatedAt = "", time.Time{}
	if ws.Empty() {
		return protocol.WorkerSettings{}, s.writeSettings(workerSettings, ChangeWorker, id, nil)
	}
	ws.Version, ws.UpdatedAt = s.newSettingsVersion()
	return ws, s.writeSettings(workerSettings, ChangeWorker, id, ws)
}

func (s *Store) AllProjectSettings() (map[string]protocol.ProjectSettings, error) {
	return allSettings[protocol.ProjectSettings](s.db, projectSettings)
}

func (s *Store) ProjectSettings(id string) (protocol.ProjectSettings, error) {
	return getSettings[protocol.ProjectSettings](s.db, projectSettings, id)
}

func (s *Store) SetProjectSettings(id string, ps protocol.ProjectSettings) (protocol.ProjectSettings, error) {
	ps.Normalize()
	ps.Version, ps.UpdatedAt = "", time.Time{}
	if ps.Empty() {
		return protocol.ProjectSettings{}, s.writeSettings(projectSettings, "", id, nil)
	}
	ps.Version, ps.UpdatedAt = s.newSettingsVersion()
	return ps, s.writeSettings(projectSettings, "", id, ps)
}
