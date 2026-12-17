package store

import (
	"database/sql"
	"errors"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

var workersSchema = schema{ddl: `
CREATE TABLE IF NOT EXISTS workers (
  id TEXT PRIMARY KEY,
  hostname TEXT NOT NULL,
  projects TEXT NOT NULL,
  active_runs TEXT NOT NULL,
  capacity INTEGER NOT NULL,
  version TEXT NOT NULL,
  last_seen INTEGER NOT NULL
);
`, columns: []column{
	{"workers", "stats", "TEXT NOT NULL DEFAULT ''"},
	{"workers", "config", "TEXT NOT NULL DEFAULT ''"},
	{"workers", "os", "TEXT NOT NULL DEFAULT ''"},
	{"workers", "arch", "TEXT NOT NULL DEFAULT ''"},
	{"workers", "binary_sha", "TEXT NOT NULL DEFAULT ''"},
	{"workers", "update_status", "TEXT NOT NULL DEFAULT ''"},
	{"workers", "update_force", "INTEGER NOT NULL DEFAULT 0"},
}}

func (s *Store) Heartbeat(id string, hb protocol.HeartbeatRequest) error {
	p, err := jsonText(hb.Projects)
	if err != nil {
		return err
	}
	a, err := jsonText(hb.ActiveRuns)
	if err != nil {
		return err
	}
	cf := ""
	if hb.Config != nil {
		if cf, err = jsonText(workerConfigs{Config: hb.Config, Base: hb.Base}); err != nil {
			return err
		}
	}
	up := ""
	if hb.Update != nil {
		if up, err = jsonText(hb.Update); err != nil {
			return err
		}
	}
	now := s.now()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var prev workerRow
	var ls int64
	err = tx.QueryRow(`SELECT hostname, projects, active_runs, capacity, version, last_seen, config, os, arch, binary_sha, update_status
		FROM workers WHERE id=?`, id).Scan(&prev.hostname, &prev.projects, &prev.activeRuns, &prev.capacity, &prev.version, &ls,
		&prev.config, &prev.os, &prev.arch, &prev.binarySHA, &prev.update)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	cur := workerRow{hb.Hostname, p, a, hb.Capacity, hb.Version, cf, hb.OS, hb.Arch, hb.BinarySHA256, up}
	changed := errors.Is(err, sql.ErrNoRows) || prev != cur || now.Sub(time.UnixMilli(ls)) >= protocol.WorkerOnlineWindow
	if _, err := tx.Exec(`INSERT INTO workers (id, hostname, projects, active_runs, capacity, version, last_seen, stats, config, os, arch, binary_sha, update_status)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET hostname=excluded.hostname, projects=excluded.projects, active_runs=excluded.active_runs,
		capacity=excluded.capacity, version=excluded.version, last_seen=excluded.last_seen, stats=excluded.stats, config=excluded.config,
		os=excluded.os, arch=excluded.arch, binary_sha=excluded.binary_sha, update_status=excluded.update_status`,
		id, hb.Hostname, p, a, hb.Capacity, hb.Version, now.UnixMilli(), jsonCol(hb.Stats), cf, hb.OS, hb.Arch, hb.BinarySHA256, up); err != nil {
		return err
	}
	if !changed {
		return tx.Commit()
	}
	if err := s.recordChange(tx, ChangeWorker, id); err != nil {
		return err
	}
	return s.commit(tx)
}

type workerRow struct {
	hostname, projects, activeRuns string
	capacity                       int
	version, config, os, arch      string
	binarySHA, update              string
}

func (s *Store) ForceUpdate(id string) (bool, error) {
	n, err := s.execChange(ChangeWorker, id, `UPDATE workers SET update_force=1 WHERE id=?`, id)
	return n > 0, err
}

func (s *Store) TakeForceUpdate(id string) (bool, error) {
	var force bool
	err := s.db.QueryRow(`SELECT update_force FROM workers WHERE id=?`, id).Scan(&force)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !force) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	n, err := s.execChange(ChangeWorker, id, `UPDATE workers SET update_force=0 WHERE id=? AND update_force=1`, id)
	return n > 0, err
}

type workerConfigs struct {
	Config *protocol.WorkerConfig `json:"config"`
	Base   *protocol.WorkerConfig `json:"base"`
}

func (s *Store) Workers() ([]protocol.Worker, error) {
	now := s.now()
	settings, err := allSettings[protocol.WorkerSettings](s.db, workerSettings)
	if err != nil {
		return nil, err
	}
	return queryAll(s.db, func(sc scanner) (protocol.Worker, error) {
		var w protocol.Worker
		var c workerConfigs
		var ls int64
		if err := sc.Scan(&w.ID, &w.Hostname, jsonCol(&w.Projects), jsonCol(&w.ActiveRuns), &w.Capacity, &w.Version, &ls,
			jsonCol(&w.Stats), jsonCol(&c), &w.OS, &w.Arch, &w.BinarySHA256, jsonCol(&w.Update), &w.UpdateForce); err != nil {
			return w, err
		}
		w.Config, w.Base = c.Config, c.Base
		w.Settings = settings[w.ID]
		w.Applied = w.Config != nil && w.Config.SettingsVersion == w.Settings.Version
		w.LastSeen = time.UnixMilli(ls).UTC()
		w.Online = now.Sub(w.LastSeen) < protocol.WorkerOnlineWindow
		return w, nil
	}, `SELECT id, hostname, projects, active_runs, capacity, version, last_seen, stats, config,
		os, arch, binary_sha, update_status, update_force FROM workers ORDER BY id`)
}

func (s *Store) MarkWorkersOffline(from, to time.Time) (int, error) {
	if !to.After(from) {
		return 0, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	ids, err := queryAll(tx, scanString, `SELECT id FROM workers WHERE last_seen > ? AND last_seen <= ?`, from.UnixMilli(), to.UnixMilli())
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	if err := s.recordChanges(tx, ChangeWorker, ids); err != nil {
		return 0, err
	}
	return len(ids), s.commit(tx)
}
