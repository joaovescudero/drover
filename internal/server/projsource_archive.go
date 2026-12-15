package server

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/joaovescudero/drover/internal/protocol"
)

// Archive limits (vars so tests can lower them).
var (
	archiveMaxDownload int64 = 50 << 20
	archiveMaxExtract  int64 = 100 << 20
	archiveMaxEntries        = 10000

	// archiveTransport is the HTTP transport of the archive source (nil =
	// http.DefaultTransport; tests trust their TLS server with it).
	archiveTransport http.RoundTripper
)

// archiveSource downloads a .tar.gz/.zip and keeps it extracted in
// <base>/archive/current. A new file is extracted into a temp dir and
// swapped in with a rename under reloadMu.
type archiveSource struct {
	url, path      string
	header, scheme string
	user           string
	hasAuth        bool
	base           string // <data_dir>/projects-source/archive
	client         *http.Client
	mask           func(string) string
	st             archiveState
	loaded         bool // current holds a good extraction
}

// archiveState is <base>/state.json (no credential in it).
type archiveState struct {
	URL          string `json:"url"` // display URL (no query): a different source discards the state
	ETag         string `json:"etag,omitempty"`
	LastModified string `json:"last_modified,omitempty"`
	SHA256       string `json:"sha256"`
	Prefix       string `json:"prefix,omitempty"` // single top dir removed from the archive
}

func newArchiveSource(c *ProjectsSourceConfig, base string) *archiveSource {
	a := &archiveSource{url: c.URL, path: c.Path, base: filepath.Join(base, "archive"), mask: func(s string) string { return s }}
	if au := c.Auth; au != nil {
		a.hasAuth, a.user, a.header = true, au.Username, au.Header
		if au.Scheme != nil {
			a.scheme = *au.Scheme
		}
	}
	a.client = &http.Client{Timeout: c.Timeout.D(), CheckRedirect: a.checkRedirect, Transport: archiveTransport}
	return a
}

// checkRedirect drops the credential when a redirect leaves the original
// host (or https). net/http only drops Authorization by itself, never a
// custom header such as PRIVATE-TOKEN.
func (a *archiveSource) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	orig := via[0].URL
	if !strings.EqualFold(req.URL.Host, orig.Host) || req.URL.Scheme != "https" {
		if a.header != "" {
			req.Header.Del(a.header)
		}
		req.Header.Del("Authorization")
	}
	return nil
}

func (a *archiveSource) kind() string { return protocol.ProjectSourceArchive }

func (a *archiveSource) current() string { return filepath.Join(a.base, "current") }

func (a *archiveSource) root() string {
	if !a.loaded {
		return ""
	}
	return filepath.Join(a.current(), filepath.FromSlash(a.st.Prefix), filepath.FromSlash(a.path))
}

func (a *archiveSource) version() string {
	if !a.loaded {
		return ""
	}
	if e := strings.Trim(strings.TrimPrefix(a.st.ETag, "W/"), `"`); e != "" {
		if len(e) > 20 {
			e = e[:20]
		}
		return e
	}
	return shortSHA(a.st.SHA256)
}

func (a *archiveSource) stateFile() string { return filepath.Join(a.base, "state.json") }

func (a *archiveSource) load() {
	b, err := os.ReadFile(a.stateFile())
	if err != nil {
		return
	}
	var st archiveState
	if json.Unmarshal(b, &st) != nil || st.URL != displayURL(a.url) || st.SHA256 == "" {
		return
	}
	a.st = st
	if fi, err := os.Stat(filepath.Join(a.current(), filepath.FromSlash(st.Prefix), filepath.FromSlash(a.path))); err == nil && fi.IsDir() {
		a.loaded = true
	}
}

func (a *archiveSource) saveState() error {
	b, _ := json.Marshal(a.st)
	tmp := a.stateFile() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, a.stateFile())
}

func (a *archiveSource) fetch(ctx context.Context, token string) (func(context.Context) (bool, error), error) {
	if err := os.MkdirAll(a.base, 0o700); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.url, nil)
	if err != nil {
		return nil, errors.New("invalid projects_source.url")
	}
	if a.loaded {
		if a.st.ETag != "" {
			req.Header.Set("If-None-Match", a.st.ETag)
		}
		if a.st.LastModified != "" {
			req.Header.Set("If-Modified-Since", a.st.LastModified)
		}
	}
	if a.hasAuth && token != "" {
		if a.user != "" {
			req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(a.user+":"+token)))
		} else if a.scheme != "" {
			req.Header.Set(a.header, a.scheme+" "+token)
		} else {
			req.Header.Set(a.header, token)
		}
	}
	req.Header.Set("User-Agent", "drover")
	resp, err := a.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // the URL may carry a signed query
		}
		return nil, fmt.Errorf("GET %s: %v", displayURL(a.url), err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotModified && a.loaded:
		return nil, nil
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, fmt.Errorf("%w (HTTP %d em %s)", errAuthRefused, resp.StatusCode, displayURL(a.url))
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("GET %s: HTTP %d", displayURL(a.url), resp.StatusCode)
	}
	f, err := os.CreateTemp(a.base, "download-")
	if err != nil {
		return nil, err
	}
	defer func() { f.Close(); os.Remove(f.Name()) }()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, archiveMaxDownload+1))
	if err != nil {
		return nil, fmt.Errorf("download: %v", err)
	}
	if n > archiveMaxDownload {
		return nil, fmt.Errorf("arquivo maior que o limite de %d MB", archiveMaxDownload>>20)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	etag, lastMod := resp.Header.Get("ETag"), resp.Header.Get("Last-Modified")
	if a.loaded && sum == a.st.SHA256 {
		a.st.ETag, a.st.LastModified = etag, lastMod
		a.saveState()
		return nil, nil
	}
	tmp, err := os.MkdirTemp(a.base, "extract-")
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(tmp)
		}
	}()
	if err := extractArchive(f, n, tmp); err != nil {
		return nil, err
	}
	prefix, err := archivePrefix(tmp, a.path)
	if err != nil {
		return nil, err
	}
	ok = true
	return func(context.Context) (bool, error) {
		defer os.RemoveAll(tmp)
		cur, old := a.current(), a.current()+".old"
		os.RemoveAll(old)
		hadCur := false
		if _, err := os.Stat(cur); err == nil {
			if err := os.Rename(cur, old); err != nil {
				return false, err
			}
			hadCur = true
		}
		if err := os.Rename(tmp, cur); err != nil {
			if hadCur {
				os.Rename(old, cur)
			}
			return false, err
		}
		os.RemoveAll(old)
		a.st = archiveState{URL: displayURL(a.url), ETag: etag, LastModified: lastMod, SHA256: sum, Prefix: prefix}
		a.loaded = true
		return true, a.saveState()
	}, nil
}

// archivePrefix returns the single top directory to strip (GitHub tarballs:
// owner-repo-sha/) and checks that the source path exists. A lone top dir
// that is itself a project (has project.yaml) is kept when path is ".".
func archivePrefix(dir, path string) (string, error) {
	isDir := func(p string) bool { fi, err := os.Stat(p); return err == nil && fi.IsDir() }
	ents, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	prefix := ""
	if len(ents) == 1 && ents[0].IsDir() {
		top := ents[0].Name()
		if path == "." {
			if _, err := os.Stat(filepath.Join(dir, top, "project.yaml")); err != nil {
				prefix = top
			}
		} else if isDir(filepath.Join(dir, top, filepath.FromSlash(path))) {
			prefix = top
		}
	}
	if !isDir(filepath.Join(dir, prefix, filepath.FromSlash(path))) {
		return "", fmt.Errorf("path %q not found in the archive", path)
	}
	return prefix, nil
}

// safeEntryName validates an archive entry name: relative, no "..". It
// returns "" for the root entry itself.
func safeEntryName(name string) (string, error) {
	n := strings.ReplaceAll(name, "\\", "/")
	if strings.HasPrefix(n, "/") || (len(n) > 1 && n[1] == ':') {
		return "", fmt.Errorf("entrada com caminho absoluto recusada: %q", name)
	}
	for _, part := range strings.Split(n, "/") {
		if part == ".." {
			return "", fmt.Errorf("entrada com .. recusada: %q", name)
		}
	}
	c := filepath.Clean(filepath.FromSlash(n))
	if c == "." {
		return "", nil
	}
	if !filepath.IsLocal(c) {
		return "", fmt.Errorf("entrada fora do diretório recusada: %q", name)
	}
	return c, nil
}

// extractArchive detects the format by its first bytes (gzip'd tar or zip)
// and extracts regular files and dirs only (symlinks, hard links and
// devices are skipped), within the entry and size limits.
func extractArchive(f *os.File, size int64, dst string) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	br := bufio.NewReader(f)
	magic, _ := br.Peek(4)
	switch {
	case len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b:
		gz, err := gzip.NewReader(br)
		if err != nil {
			return fmt.Errorf("arquivo inválido (gzip): %v", err)
		}
		defer gz.Close()
		return extractTar(tar.NewReader(gz), dst)
	case bytes.HasPrefix(magic, []byte("PK\x03\x04")) || bytes.HasPrefix(magic, []byte("PK\x05\x06")):
		zr, err := zip.NewReader(f, size)
		if err != nil {
			return fmt.Errorf("arquivo inválido (zip): %v", err)
		}
		return extractZip(zr, dst)
	}
	return errors.New("arquivo inválido: formato não reconhecido (esperado .tar.gz ou .zip)")
}

type extractBudget struct{ entries, bytes int64 }

func (b *extractBudget) entry() error {
	b.entries++
	if b.entries > int64(archiveMaxEntries) {
		return fmt.Errorf("arquivo com mais de %d entradas", archiveMaxEntries)
	}
	return nil
}

func (b *extractBudget) write(dst string, r io.Reader) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	left := archiveMaxExtract - b.bytes
	n, err := io.Copy(out, io.LimitReader(r, left+1))
	b.bytes += n
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("arquivo inválido: %v", err)
	}
	if b.bytes > archiveMaxExtract {
		return fmt.Errorf("conteúdo extraído maior que o limite de %d MB", archiveMaxExtract>>20)
	}
	return nil
}

func extractTar(tr *tar.Reader, dst string) error {
	var b extractBudget
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("arquivo inválido (tar): %v", err)
		}
		if err := b.entry(); err != nil {
			return err
		}
		if h.Typeflag == tar.TypeXGlobalHeader || h.Typeflag == tar.TypeXHeader {
			continue
		}
		name, err := safeEntryName(h.Name)
		if err != nil {
			return err
		}
		if name == "" {
			continue
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(filepath.Join(dst, name), 0o700); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA: //nolint:staticcheck // old tars use TypeRegA
			if err := b.write(filepath.Join(dst, name), tr); err != nil {
				return err
			}
		default: // symlink, hard link, device, fifo: ignored
		}
	}
}

func extractZip(zr *zip.Reader, dst string) error {
	var b extractBudget
	for _, zf := range zr.File {
		if err := b.entry(); err != nil {
			return err
		}
		name, err := safeEntryName(zf.Name)
		if err != nil {
			return err
		}
		if name == "" {
			continue
		}
		mode := zf.Mode()
		switch {
		case mode.IsDir():
			if err := os.MkdirAll(filepath.Join(dst, name), 0o700); err != nil {
				return err
			}
		case mode&fs.ModeType == 0:
			rc, err := zf.Open()
			if err != nil {
				return fmt.Errorf("arquivo inválido (zip): %v", err)
			}
			err = b.write(filepath.Join(dst, name), rc)
			rc.Close()
			if err != nil {
				return err
			}
		default: // symlink, device: ignored
		}
	}
	return nil
}
