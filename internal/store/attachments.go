package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"github.com/joaovescudero/drover/internal/attachments"
	"github.com/joaovescudero/drover/internal/protocol"
)

var attachmentsSchema = schema{ddl: `
CREATE TABLE IF NOT EXISTS attachments (
  id TEXT PRIMARY KEY,
  project TEXT NOT NULL,
  name TEXT,
  mime TEXT NOT NULL,
  size INTEGER NOT NULL,
  sha256 TEXT,
  data BLOB NOT NULL,
  created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS attachments_project ON attachments(project);
`}

func (s *Store) CreateAttachment(project, name, mime string, data []byte) (*protocol.Attachment, error) {
	id := attachments.NewID()
	sum := sha256.Sum256(data)
	now := s.now()
	if _, err := s.db.Exec(`INSERT INTO attachments (id, project, name, mime, size, sha256, data, created_at) VALUES (?,?,?,?,?,?,?,?)`,
		id, project, name, mime, len(data), hex.EncodeToString(sum[:]), data, now.UnixMilli()); err != nil {
		return nil, err
	}
	return &protocol.Attachment{ID: id, Project: project, Name: name, Mime: mime, Size: int64(len(data)),
		CreatedAt: time.UnixMilli(now.UnixMilli()).UTC()}, nil
}

func (s *Store) GetAttachment(id string) (*protocol.Attachment, []byte, error) {
	var a protocol.Attachment
	var name sql.NullString
	var data []byte
	var c int64
	err := s.db.QueryRow(`SELECT id, project, name, mime, size, data, created_at FROM attachments WHERE id=?`, id).
		Scan(&a.ID, &a.Project, &name, &a.Mime, &a.Size, &data, &c)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	a.Name, a.CreatedAt = name.String, time.UnixMilli(c).UTC()
	return &a, data, nil
}
