package workspace

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const trashPrefix = ".trash-"

func validRunID(id string) error {
	if id == "" || id == "." || strings.Contains(id, "..") || strings.ContainsAny(id, `/\`) || strings.HasPrefix(id, trashPrefix) {
		return fmt.Errorf("invalid run id %q", id)
	}
	return nil
}

func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != "." && !filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (l Layout) DiscardRun(id string) (string, error) {
	if err := validRunID(id); err != nil {
		return "", err
	}
	src := l.Run(id)
	if !within(l.Workspaces(), src) {
		return "", fmt.Errorf("run dir %s outside %s", src, l.Workspaces())
	}
	if _, err := os.Lstat(src); os.IsNotExist(err) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	trash := filepath.Join(l.Workspaces(), fmt.Sprintf("%s%s-%d", trashPrefix, id, time.Now().UnixNano()))
	if err := os.Rename(src, trash); err != nil {
		return "", err
	}
	return trash, nil
}

func (l Layout) DiscardAttachments(id string) error {
	if err := validRunID(id); err != nil {
		return err
	}
	dir := l.Attachments(id)
	if !within(filepath.Join(l.Root, "attachments"), dir) {
		return fmt.Errorf("attachments dir %s outside %s", dir, l.Root)
	}
	return RemoveTree(dir)
}

func (l Layout) PurgeTrash() error {
	ents, err := os.ReadDir(l.Workspaces())
	if os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	var first error
	for _, e := range ents {
		if !strings.HasPrefix(e.Name(), trashPrefix) {
			continue
		}
		if err := RemoveTree(filepath.Join(l.Workspaces(), e.Name())); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func RemoveTree(path string) error {
	if err := os.RemoveAll(path); err == nil {
		return nil
	}
	filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			os.Chmod(p, info.Mode().Perm()|0o700)
		}
		return nil
	})
	return os.RemoveAll(path)
}
