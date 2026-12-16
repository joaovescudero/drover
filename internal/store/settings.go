package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"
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
		args = []any{id, string(b), s.Now().UnixMilli()}
	}
	if kind == "" {
		_, err := s.db.Exec(q, args...)
		return err
	}
	_, err := s.execChange(kind, id, q, args...)
	return err
}

func (s *Store) newSettingsVersion() (string, time.Time) {
	now := s.Now().UTC()
	return strconv.FormatInt(now.UnixNano(), 36), now
}
