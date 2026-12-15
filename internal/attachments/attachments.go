// Package attachments handles images pasted in the dashboard: references in
// markdown text (`![imagem-1.png](attachment:att_x)`), and downloading them
// from the control plane to local files that agents and the gh CLI can read.
package attachments

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// MaxSize is the largest accepted image (bytes).
const MaxSize = 10 << 20

// Allowed maps accepted MIME types (detected from the bytes) to extensions.
var Allowed = map[string]string{
	"image/png":  "png",
	"image/jpeg": "jpg",
	"image/gif":  "gif",
	"image/webp": "webp",
}

// Ext returns the file extension for a MIME type ("bin" when unknown).
func Ext(mime string) string {
	if e, ok := Allowed[mime]; ok {
		return e
	}
	return "bin"
}

var (
	refRe   = regexp.MustCompile(`attachment:(att_[A-Za-z0-9_-]+)`)
	parenRe = regexp.MustCompile(`\(attachment:(att_[A-Za-z0-9_-]+)\)`)
)

// IDs returns the unique attachment ids referenced in text, in order of
// first appearance. Both `(attachment:<id>)` links and the
// `<!-- drover:attachment:<id> -->` marker match.
func IDs(text string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range refRe.FindAllStringSubmatch(text, -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	return out
}

// Marker is an invisible HTML comment that keeps an attachment id in a body
// whose image link was rewritten (e.g. by `gh issue create --attach`).
func Marker(id string) string { return "<!-- drover:attachment:" + id + " -->" }

// Ref is the markdown inserted in the text for an attachment.
func Ref(name, id string) string { return "![" + name + "](attachment:" + id + ")" }

// RewriteLinks replaces each `(attachment:<id>)` whose id has a path in
// paths with `(<path>)` followed by the marker, so the id survives after the
// link target is changed. Unknown ids are left untouched.
func RewriteLinks(text string, paths map[string]string) string {
	return parenRe.ReplaceAllStringFunc(text, func(m string) string {
		id := parenRe.FindStringSubmatch(m)[1]
		p, ok := paths[id]
		if !ok {
			return m
		}
		return "(" + p + ")" + Marker(id)
	})
}

// Fetcher downloads an attachment by id.
type Fetcher interface {
	Fetch(ctx context.Context, id string) (name, mime string, data []byte, err error)
}

// File is an attachment materialized on disk.
type File struct {
	ID   string
	Name string
	Mime string
	Path string // absolute
}

// Materialize writes each attachment to <dir>/<id>.<ext> (dir 0700, files
// 0600), skipping ids already on disk. It returns the files it has and the
// errors of the ones it could not get, keyed by id.
func Materialize(ctx context.Context, f Fetcher, dir string, ids []string) ([]File, map[string]error) {
	errs := map[string]error{}
	if len(ids) == 0 {
		return nil, errs
	}
	dir, err := filepath.Abs(dir)
	if err == nil {
		err = os.MkdirAll(dir, 0o700)
	}
	if err != nil {
		for _, id := range ids {
			errs[id] = err
		}
		return nil, errs
	}
	var out []File
	for _, id := range ids {
		if existing, _ := filepath.Glob(filepath.Join(dir, id+".*")); len(existing) > 0 {
			out = append(out, File{ID: id, Name: filepath.Base(existing[0]), Mime: mimeOf(existing[0]), Path: existing[0]})
			continue
		}
		if f == nil {
			errs[id] = fmt.Errorf("no attachment fetcher configured")
			continue
		}
		name, mime, data, err := f.Fetch(ctx, id)
		if err != nil {
			errs[id] = err
			continue
		}
		p := filepath.Join(dir, id+"."+Ext(mime))
		if err := os.WriteFile(p, data, 0o600); err != nil {
			errs[id] = err
			continue
		}
		if name == "" {
			name = filepath.Base(p)
		}
		out = append(out, File{ID: id, Name: name, Mime: mime, Path: p})
	}
	return out, errs
}

func mimeOf(path string) string {
	ext := strings.TrimPrefix(filepath.Ext(path), ".")
	for m, e := range Allowed {
		if e == ext {
			return m
		}
	}
	return "application/octet-stream"
}
