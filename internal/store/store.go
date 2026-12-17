package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/model"

	_ "modernc.org/sqlite"
)

var ErrNotFound = errors.New("not found")

var ErrConflict = errors.New("conflict")

var ErrActiveRun = errors.New("an active run for this task already exists")

type Store struct {
	db       *sql.DB
	onChange func()
	now      func() time.Time
}

type Options struct {
	Now      func() time.Time
	OnChange func()
}

func Open(path string, o Options) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	for _, m := range schemas {
		if err := m.apply(db); err != nil {
			return nil, err
		}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	st := &Store{db: db, now: o.Now, onChange: o.OnChange}
	if err := st.migrateLimitOverrides(); err != nil {
		return nil, fmt.Errorf("migrate autopilot limit overrides: %w", err)
	}
	return st, nil
}

type column struct{ table, name, def string }

type schema struct {
	ddl     string
	columns []column
}

var schemas = []schema{runsSchema, eventsSchema, ingestsSchema, attachmentsSchema, errorReportsSchema, settingsSchema, workersSchema,
	autopilotSchema, usageSchema, queueSchema, pingSchema, changesSchema, deviceSchema, pairingSchema, secretTransfersSchema, remoteLoginsSchema}

func (m schema) apply(db *sql.DB) error {
	if _, err := db.Exec(m.ddl); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	for _, c := range m.columns {
		if err := addColumn(db, c.table, c.name, c.def); err != nil {
			return fmt.Errorf("migrate %s.%s: %w", c.table, c.name, err)
		}
	}
	return nil
}

func addColumn(db *sql.DB, table, col, def string) error {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		if name == col {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	_, err = db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + col + ` ` + def)
	return err
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) newID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return s.now().UTC().Format("060102") + "-" + hex.EncodeToString(b)
}

func internalKey(id string) string {
	if i := strings.LastIndex(id, "-"); i >= 0 && len(id)-i > 7 {
		id = id[i+1 : i+7]
	}
	return model.InternalKeyPrefix + strings.ToUpper(id)
}
