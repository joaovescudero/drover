package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/format"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const baselineFile = ".comment-baseline"

var directivePrefixes = []string{
	"//go:",
	"// +build",
	"//nolint",
	"//lint:",
	"//export ",
	"//line ",
	"//extern ",
}

type group struct {
	File  string `json:"file"`
	Start int    `json:"start"`
	End   int    `json:"end"`
	Lines int    `json:"lines"`
	Text  string `json:"text"`
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "check":
		err = check()
	case "baseline":
		err = baseline()
	case "list":
		err = list(os.Args[2:])
	case "delete":
		err = del(os.Args[2:])
	case "count":
		err = count()
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage: go run ./tools/comments <command>

  check      fail if any file has more comment lines than .comment-baseline allows,
             or if the baseline is looser than the code (ratchet it down)
  baseline   rewrite .comment-baseline from the code; refuses to raise any entry
  count      print total comment lines and comment-only lines
  list [paths...]          print every comment group as JSON
  delete <targets.json>    delete the comment groups listed as [{"file","start"}]`)
	os.Exit(2)
}

func isDirective(text string) bool {
	for _, p := range directivePrefixes {
		if strings.HasPrefix(text, p) {
			return true
		}
	}
	return strings.HasPrefix(text, "// Code generated ") && strings.HasSuffix(text, " DO NOT EDIT.")
}

func goFiles(roots []string) ([]string, error) {
	if len(roots) == 0 {
		roots = []string{"."}
	}
	var files []string
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				name := d.Name()
				if path != root && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata" || name == "node_modules") {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(path, ".go") {
				files = append(files, filepath.ToSlash(filepath.Clean(path)))
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Strings(files)
	return files, nil
}

func groups(path string) ([]group, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	var out []group
	for _, cg := range f.Comments {
		lines := 0
		var text []string
		for _, c := range cg.List {
			if isDirective(c.Text) {
				continue
			}
			lines += strings.Count(c.Text, "\n") + 1
			text = append(text, c.Text)
		}
		if lines == 0 {
			continue
		}
		out = append(out, group{
			File:  path,
			Start: fset.Position(cg.Pos()).Line,
			End:   fset.Position(cg.End()).Line,
			Lines: lines,
			Text:  strings.Join(text, "\n"),
		})
	}
	return out, nil
}

func countLines(files []string) (map[string]int, error) {
	counts := map[string]int{}
	for _, f := range files {
		gs, err := groups(f)
		if err != nil {
			return nil, err
		}
		for _, g := range gs {
			counts[f] += g.Lines
		}
	}
	return counts, nil
}

func readBaseline() (map[string]int, error) {
	b := map[string]int{}
	f, err := os.Open(baselineFile)
	if errors.Is(err, os.ErrNotExist) {
		return b, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		n, path, ok := strings.Cut(line, " ")
		if !ok {
			return nil, fmt.Errorf("%s: malformed line %q", baselineFile, line)
		}
		v, err := strconv.Atoi(n)
		if err != nil {
			return nil, fmt.Errorf("%s: malformed line %q", baselineFile, line)
		}
		b[path] = v
	}
	return b, s.Err()
}

func writeBaseline(counts map[string]int) error {
	var paths []string
	for p, n := range counts {
		if n > 0 {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	var buf bytes.Buffer
	buf.WriteString("# Comment ratchet: maximum comment lines allowed per file. Only ever goes down.\n")
	buf.WriteString("# Regenerate with: go run ./tools/comments baseline\n")
	for _, p := range paths {
		fmt.Fprintf(&buf, "%d %s\n", counts[p], p)
	}
	return os.WriteFile(baselineFile, buf.Bytes(), 0o644)
}

func check() error {
	files, err := goFiles(nil)
	if err != nil {
		return err
	}
	counts, err := countLines(files)
	if err != nil {
		return err
	}
	base, err := readBaseline()
	if err != nil {
		return err
	}
	var over, under []string
	for _, f := range files {
		if counts[f] > base[f] {
			over = append(over, fmt.Sprintf("  %s: %d comment lines, baseline allows %d", f, counts[f], base[f]))
		}
	}
	for f, allowed := range base {
		if counts[f] < allowed {
			under = append(under, fmt.Sprintf("  %s: baseline allows %d, code has %d", f, allowed, counts[f]))
		}
	}
	sort.Strings(under)
	if len(over) > 0 {
		fmt.Fprintln(os.Stderr, "Comments are banned in this codebase (see docs/adr/0001-no-code-comments.md).")
		fmt.Fprintln(os.Stderr, "Delete the comment, express it in code, or record the decision in docs/adr/:")
		fmt.Fprintln(os.Stderr, strings.Join(over, "\n"))
	}
	if len(under) > 0 {
		fmt.Fprintln(os.Stderr, "Comments were removed; ratchet the baseline down with `go run ./tools/comments baseline`:")
		fmt.Fprintln(os.Stderr, strings.Join(under, "\n"))
	}
	if len(over) > 0 || len(under) > 0 {
		return errors.New("comment lint failed")
	}
	total := 0
	for _, n := range counts {
		total += n
	}
	fmt.Printf("comment lint ok: %d comment lines left under the ratchet\n", total)
	return nil
}

func baseline() error {
	files, err := goFiles(nil)
	if err != nil {
		return err
	}
	counts, err := countLines(files)
	if err != nil {
		return err
	}
	base, err := readBaseline()
	if err != nil {
		return err
	}
	var raised []string
	for _, f := range files {
		if counts[f] > base[f] {
			raised = append(raised, fmt.Sprintf("  %s: %d > %d", f, counts[f], base[f]))
		}
	}
	if len(raised) > 0 && os.Getenv("COMMENT_BASELINE_INIT") != "1" {
		return fmt.Errorf("refusing to raise the comment baseline:\n%s", strings.Join(raised, "\n"))
	}
	return writeBaseline(counts)
}

func count() error {
	files, err := goFiles(nil)
	if err != nil {
		return err
	}
	total, own := 0, 0
	for _, f := range files {
		gs, err := groups(f)
		if err != nil {
			return err
		}
		src, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		lines := strings.Split(string(src), "\n")
		for _, g := range gs {
			total += g.Lines
			for n := g.Start; n <= g.End; n++ {
				t := strings.TrimSpace(lines[n-1])
				if strings.HasPrefix(t, "//") || strings.HasPrefix(t, "/*") || strings.HasPrefix(t, "*") {
					own++
				}
			}
		}
	}
	fmt.Printf("comment lines: %d\ncomment-only lines (shed on deletion): %d\n", total, own)
	return nil
}

func list(paths []string) error {
	files, err := goFiles(paths)
	if err != nil {
		return err
	}
	var all []group
	for _, f := range files {
		gs, err := groups(f)
		if err != nil {
			return err
		}
		all = append(all, gs...)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(all)
}

type target struct {
	File  string `json:"file"`
	Start int    `json:"start"`
}

func del(args []string) error {
	if len(args) != 1 {
		usage()
	}
	raw, err := os.ReadFile(args[0])
	if err != nil {
		return err
	}
	var targets []target
	if err := json.Unmarshal(raw, &targets); err != nil {
		return err
	}
	byFile := map[string]map[int]bool{}
	for _, t := range targets {
		f := filepath.ToSlash(filepath.Clean(t.File))
		if byFile[f] == nil {
			byFile[f] = map[int]bool{}
		}
		byFile[f][t.Start] = true
	}
	var files []string
	for f := range byFile {
		files = append(files, f)
	}
	sort.Strings(files)
	deleted := 0
	for _, f := range files {
		n, err := deleteInFile(f, byFile[f])
		if err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		deleted += n
	}
	fmt.Printf("deleted %d comment groups in %d files\n", deleted, len(files))
	return nil
}

type span struct{ from, to int }

func deleteInFile(path string, starts map[int]bool) (int, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, parser.ParseComments)
	if err != nil {
		return 0, err
	}
	var spans []span
	matched := map[int]bool{}
	for _, cg := range f.Comments {
		line := fset.Position(cg.Pos()).Line
		if !starts[line] {
			continue
		}
		for _, c := range cg.List {
			if isDirective(c.Text) {
				continue
			}
			from := fset.Position(c.Pos()).Offset
			to := fset.Position(c.End()).Offset
			lineStart := bytes.LastIndexByte(src[:from], '\n') + 1
			lineEnd := len(src)
			if i := bytes.IndexByte(src[to:], '\n'); i >= 0 {
				lineEnd = to + i
			}
			before := strings.TrimSpace(string(src[lineStart:from]))
			after := strings.TrimSpace(string(src[to:lineEnd]))
			switch {
			case before == "" && after == "":
				end := lineEnd
				if end < len(src) {
					end++
				}
				spans = append(spans, span{lineStart, end})
			case after == "":
				for from > lineStart && (src[from-1] == ' ' || src[from-1] == '\t') {
					from--
				}
				spans = append(spans, span{from, to})
			default:
				spans = append(spans, span{from, to})
			}
		}
		matched[line] = true
	}
	for l := range starts {
		if !matched[l] {
			return 0, fmt.Errorf("no comment group starts on line %d", l)
		}
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].from > spans[j].from })
	out := src
	for _, s := range spans {
		out = append(out[:s.from:s.from], out[s.to:]...)
	}
	formatted, err := format.Source(out)
	if err != nil {
		return 0, fmt.Errorf("result does not format: %w", err)
	}
	return len(matched), os.WriteFile(path, formatted, 0o644)
}
