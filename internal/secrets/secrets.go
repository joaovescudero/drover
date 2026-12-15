// Package secrets resolves secret references for a single project.
//
// Secrets never live in the control plane. Each worker host keeps one dotenv
// file per project (<data>/secrets/<project>.env, mode 0600) and a project can
// only ever resolve references against its own file. Supported references:
//
//	secret:NAME   value of NAME in the project's secrets file
//	              (a value written as NAME=!command is the command's output)
//	file:/path    contents of a file (trimmed)
//	osenv:NAME    worker process environment (explicit opt-in, avoid)
//	anything else literal value (only for non-sensitive fields)
package secrets

import (
	"bufio"
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Resolver resolves secret references for exactly one project.
type Resolver struct {
	project string
	values  map[string]string
}

// Load reads <dir>/<project>.env. A missing file yields an empty resolver.
func Load(dir, project string) (*Resolver, error) {
	r := &Resolver{project: project, values: map[string]string{}}
	path := filepath.Join(dir, project+".env")
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("secrets file %s must not be readable by group/others (chmod 600)", path)
	}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
			v = v[1 : len(v)-1]
		}
		if strings.HasPrefix(v, "!") {
			// NAME=!command — value is the command's stdout, evaluated on this
			// host only (e.g. GITHUB_TOKEN=!gh auth token, or a password manager CLI).
			out, err := exec.Command("sh", "-c", v[1:]).Output()
			if err != nil {
				return nil, fmt.Errorf("secrets %s: command for %s failed: %v", path, strings.TrimSpace(k), err)
			}
			v = strings.TrimSpace(string(out))
		}
		r.values[strings.TrimSpace(k)] = v
	}
	return r, sc.Err()
}

// NewStatic builds a resolver from a map (tests, single-process dev).
func NewStatic(project string, values map[string]string) *Resolver {
	return &Resolver{project: project, values: values}
}

// Resolve turns a reference into its value. Empty ref returns "".
func (r *Resolver) Resolve(ref string) (string, error) {
	switch {
	case ref == "":
		return "", nil
	case strings.HasPrefix(ref, "secret:"):
		name := strings.TrimPrefix(ref, "secret:")
		v, ok := r.values[name]
		if !ok {
			return "", fmt.Errorf("project %s: secret %q not set in secrets file", r.project, name)
		}
		return v, nil
	case strings.HasPrefix(ref, "file:"):
		path := os.ExpandEnv(strings.TrimPrefix(ref, "file:"))
		if strings.HasPrefix(path, "~/") {
			home, _ := os.UserHomeDir()
			path = filepath.Join(home, path[2:])
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("project %s: %w", r.project, err)
		}
		return strings.TrimSpace(string(b)), nil
	case strings.HasPrefix(ref, "osenv:"):
		name := strings.TrimPrefix(ref, "osenv:")
		v, ok := os.LookupEnv(name)
		if !ok {
			return "", fmt.Errorf("project %s: env var %q not set", r.project, name)
		}
		return v, nil
	default:
		return ref, nil
	}
}

// Optional is Resolve that returns "" on error (for optional fields).
func (r *Resolver) Optional(ref string) string {
	v, _ := r.Resolve(ref)
	return v
}

// Get returns a raw value from the project secrets file. Used to
// inject project-scoped env vars into shell steps when explicitly requested.
func (r *Resolver) Get(name string) (string, bool) {
	v, ok := r.values[name]
	return v, ok
}

// Redact replaces every known secret value (len >= 6) in s with "***".
// Values are replaced longest first (ties broken lexicographically) so a
// secret that is a prefix/substring of another can never expose the rest
// of the longer one, and the result is deterministic.
//
// Sequential strings.ReplaceAll is used on purpose instead of a single
// strings.NewReplacer: the replacer picks the first match at each position in
// argument order, so for secrets "xxabcdef" and "abcdef12345" in
// "xxabcdef12345" it would emit "***12345" instead of "xx***".
//
// Known limitation: two secrets of the same length that only partly overlap
// (e.g. "abcdefgh" and "cdefghij" in "abcdefghij") can still leave a few
// characters visible; masking the union of overlapping matches is not done.
//
// The list is rebuilt on every call because NewStatic keeps the caller's map,
// whose values may change after construction.
func (r *Resolver) Redact(s string) string {
	if s == "" || len(r.values) == 0 {
		return s
	}
	vals := make([]string, 0, len(r.values))
	for _, v := range r.values {
		if len(v) >= 6 {
			vals = append(vals, v)
		}
	}
	slices.SortFunc(vals, func(a, b string) int {
		if c := cmp.Compare(len(b), len(a)); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	vals = slices.Compact(vals)
	for _, v := range vals {
		s = strings.ReplaceAll(s, v, "***")
	}
	return s
}

var (
	authRe   = regexp.MustCompile(`(?i)(authorization"?\s*[:=]\s*"?(?:bearer\s+|basic\s+|token\s+)?)[^\s"',]+`)
	bearerRe = regexp.MustCompile(`(?i)\b(bearer\s+)[A-Za-z0-9._~+/=-]{8,}`)
)

// RedactAuthorization masks Authorization header values and bearer tokens in s.
func RedactAuthorization(s string) string {
	s = authRe.ReplaceAllString(s, "${1}***")
	return bearerRe.ReplaceAllString(s, "${1}***")
}
