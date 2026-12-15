package store

import (
	"path/filepath"
	"testing"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
)

func TestProjectSettingsCRUD(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if ps, err := s.ProjectSettings("alpha"); err != nil || !ps.Empty() || ps.Version != "" {
		t.Fatalf("none yet: %+v %v", ps, err)
	}
	one := 1
	saved, err := s.SetProjectSettings("alpha", protocol.ProjectSettings{Intake: &config.IntakeSettings{MaxConcurrent: &one}})
	if err != nil || saved.Version == "" || saved.UpdatedAt.IsZero() {
		t.Fatalf("saved %+v %v", saved, err)
	}
	got, _ := s.ProjectSettings("alpha")
	if got.Version != saved.Version || *got.Intake.MaxConcurrent != 1 {
		t.Fatalf("got %+v", got)
	}
	if all, _ := s.AllProjectSettings(); len(all) != 1 || all["alpha"].Version != saved.Version {
		t.Fatalf("all %+v", all)
	}
	// nothing set (empty sub-blocks too) deletes the row
	if _, err := s.SetProjectSettings("alpha", protocol.ProjectSettings{AI: &config.AISettings{}}); err != nil {
		t.Fatal(err)
	}
	if all, _ := s.AllProjectSettings(); len(all) != 0 {
		t.Fatalf("row left: %+v", all)
	}
}
