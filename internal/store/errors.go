package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

// ErrorReport is one deduplicated drover failure (server.yaml
// error_reports), keyed by the fingerprint of its normalized message.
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

// Link is the best reference to the report: the tracker task, else the ingest.
func (r *ErrorReport) Link() string {
	if r.TaskURL != "" {
		return r.TaskURL
	}
	if r.TaskKey != "" {
		return r.TaskKey
	}
	return "ingest " + r.IngestID
}

// ErrorOccurrence is one observed failure to record.
type ErrorOccurrence struct {
	Fingerprint string
	Kind        string // run | ingest | process
	Project     string // affected project (may be empty for server-wide errors)
	RunID       string
	Count       int // occurrences this record stands for (>=1)
	At          time.Time
	// New report (used only when a new ingest must be created).
	Target   string // destination project
	Title    string
	Briefing string
	Labels   []string
}

// Outcomes of RecordError.
const (
	ErrorDeduped  = "deduped"  // known fingerprint within the window: counted only
	ErrorReported = "reported" // new ingest created
	ErrorLimited  = "limited"  // daily limit reached: nothing recorded
)

const errorReportCols = `fingerprint, kind, first_seen, last_seen, reported_at, count, last_run_id, projects, ingest_id, task_key, task_url`

func scanErrorReport(sc interface{ Scan(...any) error }) (*ErrorReport, error) {
	var r ErrorReport
	var f, l, rep int64
	var projects string
	err := sc.Scan(&r.Fingerprint, &r.Kind, &f, &l, &rep, &r.Count, &r.LastRunID, &projects, &r.IngestID, &r.TaskKey, &r.TaskURL)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	json.Unmarshal([]byte(projects), &r.Projects)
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

// RecordError deduplicates an occurrence and, when it is new (or its last
// report is older than window) and fewer than maxPerDay reports were created
// in the last 24h, creates the error_report ingest. The check, the upsert and
// the ingest creation happen in one transaction so concurrent occurrences of
// the same failure never produce two reports.
func (s *Store) RecordError(o ErrorOccurrence, window time.Duration, maxPerDay int) (string, *ErrorReport, error) {
	if o.Count <= 0 {
		o.Count = 1
	}
	if o.At.IsZero() {
		o.At = time.Now()
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", nil, err
	}
	defer tx.Rollback()
	cur, err := scanErrorReport(tx.QueryRow(`SELECT `+errorReportCols+` FROM error_reports WHERE fingerprint=?`, o.Fingerprint))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return "", nil, err
	}
	now := time.Now()
	if cur != nil && now.Sub(cur.ReportedAt) < window {
		cur.Count += o.Count
		cur.LastSeen = o.At.UTC()
		cur.Projects = addProject(cur.Projects, o.Project)
		if o.RunID != "" {
			cur.LastRunID = o.RunID
		}
		p, _ := json.Marshal(cur.Projects)
		if _, err := tx.Exec(`UPDATE error_reports SET count=?, last_seen=?, projects=?, last_run_id=? WHERE fingerprint=?`,
			cur.Count, cur.LastSeen.UnixMilli(), string(p), cur.LastRunID, cur.Fingerprint); err != nil {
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
	ingestID, err := insertIngest(tx, o.Target, o.Title, o.Briefing, o.Labels, protocol.SourceErrorReport, "")
	if err != nil {
		return "", nil, err
	}
	rep := &ErrorReport{Fingerprint: o.Fingerprint, Kind: o.Kind, FirstSeen: o.At.UTC(), LastSeen: o.At.UTC(), ReportedAt: now.UTC(),
		Count: o.Count, LastRunID: o.RunID, Projects: addProject(nil, o.Project), IngestID: ingestID}
	if cur != nil { // seen before, but its report is older than the window
		rep.FirstSeen = cur.FirstSeen
		rep.Count += cur.Count
		for _, p := range cur.Projects {
			rep.Projects = addProject(rep.Projects, p)
		}
	}
	p, _ := json.Marshal(rep.Projects)
	if _, err := tx.Exec(`INSERT OR REPLACE INTO error_reports (`+errorReportCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		rep.Fingerprint, rep.Kind, rep.FirstSeen.UnixMilli(), rep.LastSeen.UnixMilli(), rep.ReportedAt.UnixMilli(), rep.Count,
		rep.LastRunID, string(p), rep.IngestID, "", ""); err != nil {
		return "", nil, err
	}
	return ErrorReported, rep, tx.Commit()
}

// BumpErrorReportFor counts a new failure against the report that created
// the given error_report task (anti-loop: such failures never open a new
// report). Returns ErrNotFound when no report matches.
func (s *Store) BumpErrorReportFor(project, taskKey, runID string) (*ErrorReport, error) {
	var ingestID string
	err := s.db.QueryRow(`SELECT id FROM ingests WHERE source=? AND (run_id=? OR (project=? AND task_key=? AND task_key<>''))
		ORDER BY created_at DESC LIMIT 1`, protocol.SourceErrorReport, runID, project, taskKey).Scan(&ingestID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	r, err := scanErrorReport(s.db.QueryRow(`SELECT `+errorReportCols+` FROM error_reports WHERE ingest_id=? OR (task_key=? AND task_key<>'')
		ORDER BY reported_at DESC LIMIT 1`, ingestID, taskKey))
	if err != nil {
		return nil, err
	}
	r.Count++
	r.LastSeen = time.Now().UTC()
	_, err = s.db.Exec(`UPDATE error_reports SET count=?, last_seen=? WHERE fingerprint=?`, r.Count, r.LastSeen.UnixMilli(), r.Fingerprint)
	return r, err
}

// SetErrorReportTask records the tracker task created for a report's ingest.
func (s *Store) SetErrorReportTask(ingestID, taskKey, taskURL string) error {
	_, err := s.db.Exec(`UPDATE error_reports SET task_key=?, task_url=? WHERE ingest_id=?`, taskKey, taskURL, ingestID)
	return err
}

// ErrorReportByIngest returns the report that created an ingest.
func (s *Store) ErrorReportByIngest(ingestID string) (*ErrorReport, error) {
	return scanErrorReport(s.db.QueryRow(`SELECT `+errorReportCols+` FROM error_reports WHERE ingest_id=?`, ingestID))
}

// GetErrorReport returns a report by fingerprint.
func (s *Store) GetErrorReport(fingerprint string) (*ErrorReport, error) {
	return scanErrorReport(s.db.QueryRow(`SELECT `+errorReportCols+` FROM error_reports WHERE fingerprint=?`, fingerprint))
}

// CountNewReportsSince counts reports created (ingest opened) after t.
func (s *Store) CountNewReportsSince(t time.Time) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM error_reports WHERE reported_at > ?`, t.UnixMilli()).Scan(&n)
	return n, err
}

// ProblemEvents returns the last n error/warn events of a run, oldest first.
func (s *Store) ProblemEvents(runID string, n int) ([]protocol.Event, error) {
	rows, err := s.db.Query(`SELECT id, run_id, ts, step, kind, message FROM events WHERE run_id=? AND kind IN ('error','warn')
		ORDER BY id DESC LIMIT ?`, runID, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []protocol.Event
	for rows.Next() {
		var e protocol.Event
		var ts int64
		if err := rows.Scan(&e.ID, &e.RunID, &ts, &e.Step, &e.Kind, &e.Message); err != nil {
			return nil, err
		}
		e.TS = time.UnixMilli(ts).UTC()
		out = append([]protocol.Event{e}, out...)
	}
	return out, rows.Err()
}
