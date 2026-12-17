package store

import (
	"errors"
	"slices"
	"sort"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

type ErrorReport struct {
	Fingerprint string
	Kind        string
	FirstSeen   time.Time
	LastSeen    time.Time
	ReportedAt  time.Time
	Count       int
	LastRunID   string
	Projects    []string
	IngestID    string
	TaskKey     string
	TaskURL     string
}

func (r *ErrorReport) Link() string {
	if r.TaskURL != "" {
		return r.TaskURL
	}
	if r.TaskKey != "" {
		return r.TaskKey
	}
	return "ingest " + r.IngestID
}

type ErrorOccurrence struct {
	Fingerprint string
	Kind        string
	Project     string
	RunID       string
	Count       int
	At          time.Time
	Target      string
	Title       string
	Briefing    string
	Labels      []string
}

const (
	ErrorDeduped  = "deduped"
	ErrorReported = "reported"
	ErrorLimited  = "limited"
)

const errorReportCols = `fingerprint, kind, first_seen, last_seen, reported_at, count, last_run_id, projects, ingest_id, task_key, task_url`

func scanErrorReport(sc scanner) (*ErrorReport, error) {
	var r ErrorReport
	var f, l, rep int64
	err := sc.Scan(&r.Fingerprint, &r.Kind, &f, &l, &rep, &r.Count, &r.LastRunID, jsonCol(&r.Projects), &r.IngestID, &r.TaskKey, &r.TaskURL)
	if err != nil {
		return nil, err
	}
	r.FirstSeen, r.LastSeen, r.ReportedAt = time.UnixMilli(f).UTC(), time.UnixMilli(l).UTC(), time.UnixMilli(rep).UTC()
	return &r, nil
}

func addProject(list []string, p string) []string {
	if p == "" {
		return list
	}
	for _, x := range list {
		if x == p {
			return list
		}
	}
	list = append(list, p)
	sort.Strings(list)
	return list
}

func (s *Store) RecordError(o ErrorOccurrence, window time.Duration, maxPerDay int) (string, *ErrorReport, error) {
	if o.Count <= 0 {
		o.Count = 1
	}
	if o.At.IsZero() {
		o.At = s.now()
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", nil, err
	}
	defer tx.Rollback()
	cur, err := queryOne(tx, scanErrorReport, `SELECT `+errorReportCols+` FROM error_reports WHERE fingerprint=?`, o.Fingerprint)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return "", nil, err
	}
	now := o.At
	if cur != nil && now.Sub(cur.ReportedAt) < window {
		cur.Count += o.Count
		cur.LastSeen = o.At.UTC()
		cur.Projects = addProject(cur.Projects, o.Project)
		if o.RunID != "" {
			cur.LastRunID = o.RunID
		}
		if _, err := tx.Exec(`UPDATE error_reports SET count=?, last_seen=?, projects=?, last_run_id=? WHERE fingerprint=?`,
			cur.Count, cur.LastSeen.UnixMilli(), jsonCol(cur.Projects), cur.LastRunID, cur.Fingerprint); err != nil {
			return "", nil, err
		}
		return ErrorDeduped, cur, tx.Commit()
	}
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM error_reports WHERE reported_at > ?`, now.Add(-24*time.Hour).UnixMilli()).Scan(&n); err != nil {
		return "", nil, err
	}
	if n >= maxPerDay {
		return ErrorLimited, cur, nil
	}
	ingestID, err := s.insertIngest(tx, NewIngest{Project: o.Target, Title: o.Title, Briefing: o.Briefing, Labels: o.Labels, Source: protocol.SourceErrorReport})
	if err != nil {
		return "", nil, err
	}
	rep := &ErrorReport{Fingerprint: o.Fingerprint, Kind: o.Kind, FirstSeen: o.At.UTC(), LastSeen: o.At.UTC(), ReportedAt: now.UTC(),
		Count: o.Count, LastRunID: o.RunID, Projects: addProject(nil, o.Project), IngestID: ingestID}
	if cur != nil {
		rep.FirstSeen = cur.FirstSeen
		rep.Count += cur.Count
		for _, p := range cur.Projects {
			rep.Projects = addProject(rep.Projects, p)
		}
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO error_reports (`+errorReportCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		rep.Fingerprint, rep.Kind, rep.FirstSeen.UnixMilli(), rep.LastSeen.UnixMilli(), rep.ReportedAt.UnixMilli(), rep.Count,
		rep.LastRunID, jsonCol(rep.Projects), rep.IngestID, "", ""); err != nil {
		return "", nil, err
	}
	return ErrorReported, rep, tx.Commit()
}

func (s *Store) BumpErrorReportFor(project, taskKey, runID string) (*ErrorReport, error) {
	ingestID, err := queryOne(s.db, scanString, `SELECT id FROM ingests WHERE source=? AND (run_id=? OR (project=? AND task_key=? AND task_key<>''))
		ORDER BY created_at DESC LIMIT 1`, protocol.SourceErrorReport, runID, project, taskKey)
	if err != nil {
		return nil, err
	}
	r, err := queryOne(s.db, scanErrorReport, `SELECT `+errorReportCols+` FROM error_reports WHERE ingest_id=? OR (task_key=? AND task_key<>'')
		ORDER BY reported_at DESC LIMIT 1`, ingestID, taskKey)
	if err != nil {
		return nil, err
	}
	r.Count++
	r.LastSeen = s.now().UTC()
	_, err = s.db.Exec(`UPDATE error_reports SET count=?, last_seen=? WHERE fingerprint=?`, r.Count, r.LastSeen.UnixMilli(), r.Fingerprint)
	return r, err
}

func (s *Store) SetErrorReportTask(ingestID, taskKey, taskURL string) error {
	_, err := s.db.Exec(`UPDATE error_reports SET task_key=?, task_url=? WHERE ingest_id=?`, taskKey, taskURL, ingestID)
	return err
}

func (s *Store) ErrorReportByIngest(ingestID string) (*ErrorReport, error) {
	return queryOne(s.db, scanErrorReport, `SELECT `+errorReportCols+` FROM error_reports WHERE ingest_id=?`, ingestID)
}

func (s *Store) ProblemEvents(runID string, n int) ([]protocol.Event, error) {
	evs, err := queryAll(s.db, scanEvent, `SELECT `+eventCols+` FROM events WHERE run_id=? AND `+in("kind", protocol.EventError, protocol.EventWarn)+`
		ORDER BY id DESC LIMIT ?`, runID, n)
	slices.Reverse(evs)
	return evs, err
}

var errorReportsSchema = schema{ddl: `
CREATE TABLE IF NOT EXISTS error_reports (
  fingerprint TEXT PRIMARY KEY,
  kind TEXT NOT NULL,
  first_seen INTEGER NOT NULL,
  last_seen INTEGER NOT NULL,
  reported_at INTEGER NOT NULL,   -- when ingest_id was created (dedup window + daily limit)
  count INTEGER NOT NULL DEFAULT 0,
  last_run_id TEXT NOT NULL DEFAULT '',
  projects TEXT NOT NULL DEFAULT '[]',
  ingest_id TEXT NOT NULL DEFAULT '',
  task_key TEXT NOT NULL DEFAULT '',
  task_url TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS error_reports_ingest ON error_reports(ingest_id);
`}
