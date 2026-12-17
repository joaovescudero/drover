package secrets

import (
	"bytes"
	"os"
	"slices"
	"strings"

	"github.com/joaovescudero/drover/internal/fsutil"
)

type Entry struct {
	Key  string
	Line string
}

func Parse(data []byte) []Entry {
	var all []Entry
	for _, line := range strings.Split(string(data), "\n") {
		if k, ok := entryKey(line); ok {
			all = append(all, Entry{Key: k, Line: line})
		}
	}
	last := map[string]int{}
	for i, e := range all {
		last[e.Key] = i
	}
	out := make([]Entry, 0, len(last))
	for i, e := range all {
		if last[e.Key] == i {
			out = append(out, e)
		}
	}
	return out
}

func entryKey(line string) (string, bool) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", false
	}
	line = strings.TrimPrefix(line, "export ")
	k, _, ok := strings.Cut(line, "=")
	if !ok {
		return "", false
	}
	k = strings.TrimSpace(k)
	return k, k != ""
}

func Filter(entries []Entry, keys []string) ([]byte, []string) {
	var missing []string
	for _, k := range keys {
		if !slices.ContainsFunc(entries, func(e Entry) bool { return e.Key == k }) {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return nil, missing
	}
	var b bytes.Buffer
	for _, e := range entries {
		if slices.Contains(keys, e.Key) {
			b.WriteString(e.Line)
			b.WriteByte('\n')
		}
	}
	return b.Bytes(), nil
}

func Keys(entries []Entry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Key
	}
	return out
}

func Merge(existing, incoming []byte) []byte {
	lines := strings.Split(string(existing), "\n")
	pos := map[string]int{}
	for i, l := range lines {
		if k, ok := entryKey(l); ok {
			pos[k] = i
		}
	}
	var added []string
	for _, e := range Parse(incoming) {
		if i, ok := pos[e.Key]; ok {
			lines[i] = e.Line
		} else {
			added = append(added, e.Line)
		}
	}
	out := strings.Join(lines, "\n")
	if len(added) > 0 {
		if out != "" && !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
		out += strings.Join(added, "\n") + "\n"
	}
	return []byte(out)
}

func WriteFile(dataDir, project string, data []byte) error {
	if err := os.MkdirAll(Dir(dataDir), 0o700); err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(File(dataDir, project), data, 0o600)
}
