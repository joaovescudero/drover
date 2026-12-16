package attachments

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const MaxSize = 10 << 20

var Allowed = map[string]string{
	"image/png":  "png",
	"image/jpeg": "jpg",
	"image/gif":  "gif",
	"image/webp": "webp",
}

func Ext(mime string) string {
	if e, ok := Allowed[mime]; ok {
		return e
	}
	return "bin"
}

const idPrefix = "att_"

func NewID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return idPrefix + base64.RawURLEncoding.EncodeToString(b)
}

var (
	idPattern = `(` + idPrefix + `[A-Za-z0-9_-]+)`
	refRe     = regexp.MustCompile(`attachment:` + idPattern)
	parenRe   = regexp.MustCompile(`\(attachment:` + idPattern + `\)`)
)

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

func marker(id string) string { return "<!-- drover:attachment:" + id + " -->" }

func Ref(name, id string) string { return "![" + name + "](attachment:" + id + ")" }

func RewriteLinks(text string, paths map[string]string) string {
	return parenRe.ReplaceAllStringFunc(text, func(m string) string {
		id := parenRe.FindStringSubmatch(m)[1]
		p, ok := paths[id]
		if !ok {
			return m
		}
		return "(" + p + ")" + marker(id)
	})
}

type Fetcher interface {
	Fetch(ctx context.Context, id string) (name, mime string, data []byte, err error)
}

type File struct {
	ID   string
	Name string
	Mime string
	Path string
}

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
