package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

var legacyColumns = []struct{ table, col, dflt string }{
	{"decisions", "answers", "'[]'"},
	{"decisions", "changes", "0"},
	{"runs", "failure_kind", "''"},
	{"runs", "error_step", "''"},
	{"runs", "error_step_type", "''"},
	{"ingests", "source", "'inbox'"},
	{"workers", "stats", "''"},
	{"workers", "config", "''"},
}

func columnDefault(t *testing.T, db *sql.DB, table, col string) (string, bool) {
	t.Helper()
	var dflt sql.NullString
	err := db.QueryRow(`SELECT dflt_value FROM pragma_table_info(?) WHERE name = ?`, table, col).Scan(&dflt)
	if err == sql.ErrNoRows {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return dflt.String, true
}

func TestLegacyColumnsMigrate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	s, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range legacyColumns {
		if d, ok := columnDefault(t, s.db, c.table, c.col); !ok || d != c.dflt {
			t.Fatalf("fresh %s.%s default = %q present=%v, want %q", c.table, c.col, d, ok, c.dflt)
		}
	}
	if _, err := s.db.Exec(`INSERT INTO ingests (id, project, briefing, status, created_at, updated_at) VALUES ('i1','p','b','pending',1,1);
		INSERT INTO workers (id, hostname, projects, active_runs, capacity, version, last_seen) VALUES ('w1','h','[]','[]',1,'v',1);
		INSERT INTO decisions (run_id, key, approved, at) VALUES ('r1','k',1,1);`); err != nil {
		t.Fatal(err)
	}
	var source string
	if err := s.db.QueryRow(`SELECT source FROM ingests WHERE id='i1'`).Scan(&source); err != nil || source != "inbox" {
		t.Fatalf("fresh ingest source = %q %v", source, err)
	}
	if _, err := s.db.Exec(`UPDATE workers SET stats='{"x":1}', config='cfg' WHERE id='w1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`ALTER TABLE ingests DROP COLUMN source; ALTER TABLE decisions DROP COLUMN answers; ALTER TABLE runs DROP COLUMN error_step`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	for i := 0; i < 2; i++ {
		s, err = Open(path, Options{})
		if err != nil {
			t.Fatalf("reopen #%d: %v", i, err)
		}
		for _, c := range legacyColumns {
			if d, ok := columnDefault(t, s.db, c.table, c.col); !ok || d != c.dflt {
				t.Fatalf("reopen #%d %s.%s default = %q present=%v, want %q", i, c.table, c.col, d, ok, c.dflt)
			}
		}
		var answers, stats, config string
		if err := s.db.QueryRow(`SELECT source FROM ingests WHERE id='i1'`).Scan(&source); err != nil || source != "inbox" {
			t.Fatalf("migrated ingest source = %q %v", source, err)
		}
		if err := s.db.QueryRow(`SELECT answers FROM decisions WHERE run_id='r1'`).Scan(&answers); err != nil || answers != "[]" {
			t.Fatalf("migrated decision answers = %q %v", answers, err)
		}
		if err := s.db.QueryRow(`SELECT stats, config FROM workers WHERE id='w1'`).Scan(&stats, &config); err != nil || stats != `{"x":1}` || config != "cfg" {
			t.Fatalf("worker data = %q %q %v", stats, config, err)
		}
		s.Close()
	}
}

func TestLegacyColumnMigrateError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.sqlite")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE VIEW decisions AS SELECT '' AS run_id, '' AS key, 0 AS approved, '' AS comment, 0 AS at`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	s, err := Open(path, Options{})
	if err == nil {
		s.Close()
		t.Fatal("Open succeeded on a failing migration")
	}
	if !strings.HasPrefix(err.Error(), "migrate decisions.answers: ") {
		t.Fatalf("err = %v", err)
	}
}
