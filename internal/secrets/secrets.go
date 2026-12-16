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

type Resolver struct {
	project string
	values  map[string]string
}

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

func NewStatic(project string, values map[string]string) *Resolver {
	return &Resolver{project: project, values: values}
}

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

func (r *Resolver) Optional(ref string) string {
	v, _ := r.Resolve(ref)
	return v
}

func (r *Resolver) Get(name string) (string, bool) {
	v, ok := r.values[name]
	return v, ok
}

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
	slices.Sort(vals)
	vals = slices.Compact(vals)
	type span struct{ start, end int }
	var spans []span
	for _, v := range vals {
		for i := 0; ; {
			j := strings.Index(s[i:], v)
			if j < 0 {
				break
			}
			spans = append(spans, span{i + j, i + j + len(v)})
			i += j + 1
		}
	}
	if len(spans) == 0 {
		return s
	}
	slices.SortFunc(spans, func(a, b span) int { return cmp.Compare(a.start, b.start) })
	var b strings.Builder
	b.Grow(len(s))
	prev := 0
	cur := spans[0]
	for _, sp := range spans[1:] {
		if sp.start < cur.end {
			cur.end = max(cur.end, sp.end)
			continue
		}
		b.WriteString(s[prev:cur.start])
		b.WriteString("***")
		prev = cur.end
		cur = sp
	}
	b.WriteString(s[prev:cur.start])
	b.WriteString("***")
	b.WriteString(s[cur.end:])
	return b.String()
}

var (
	authRe   = regexp.MustCompile(`(?i)(authorization"?\s*[:=]\s*"?(?:bearer\s+|basic\s+|token\s+)?)[^\s"',]+`)
	bearerRe = regexp.MustCompile(`(?i)\b(bearer\s+)[A-Za-z0-9._~+/=-]{8,}`)
)

func RedactAuthorization(s string) string {
	s = authRe.ReplaceAllString(s, "${1}***")
	return bearerRe.ReplaceAllString(s, "${1}***")
}
