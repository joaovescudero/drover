package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"text/template"

	"github.com/joaovescudero/drover/internal/textutil"
)

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

func slug(s string) string {
	s = textutil.FoldAccents(strings.ToLower(s))
	s = strings.Trim(slugRe.ReplaceAllString(s, "-"), "-")
	if len(s) > 40 {
		s = strings.TrimRight(s[:40], "-")
	}
	return s
}

var funcs = template.FuncMap{
	"lower": strings.ToLower,
	"upper": strings.ToUpper,
	"trim":  strings.TrimSpace,
	"slug":  slug,
	"join":  func(sep string, v any) string { return joinAny(sep, v) },
	"contains": func(substr, s string) bool {
		return strings.Contains(s, substr)
	},
	"trunc": func(n int, s string) string {
		if n <= 0 {
			return ""
		}
		if t := textutil.Truncate(s, n); t != s {
			return strings.TrimSuffix(t, "…")
		}
		return s
	},
	"json": func(v any) string {
		b, _ := json.MarshalIndent(v, "", "  ")
		return string(b)
	},
	"default": func(def, v any) any {
		if v == nil || v == "" || v == 0 || v == false {
			return def
		}
		return v
	},
	"indent": func(n int, s string) string {
		pad := strings.Repeat(" ", n)
		return pad + strings.ReplaceAll(s, "\n", "\n"+pad)
	},
	"num": toFloat,
	"len0": func(v any) int {
		switch x := v.(type) {
		case []any:
			return len(x)
		case map[string]any:
			return len(x)
		case string:
			return len(x)
		}
		return 0
	},
}

func joinAny(sep string, v any) string {
	switch l := v.(type) {
	case nil:
		return ""
	case []string:
		return strings.Join(l, sep)
	case []any:
		parts := make([]string, len(l))
		for i, x := range l {
			parts[i] = fmt.Sprint(x)
		}
		return strings.Join(parts, sep)
	}
	return fmt.Sprint(v)
}

func toFloat(v any) float64 {
	switch x := v.(type) {
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case float64:
		return x
	case bool:
		if x {
			return 1
		}
	case string:
		var f float64
		fmt.Sscan(x, &f)
		return f
	}
	return 0
}

func render(name, text string, data any) (string, error) {
	if !strings.Contains(text, "{{") {
		return text, nil
	}
	t, err := template.New(name).Funcs(funcs).Option("missingkey=zero").Parse(text)
	if err != nil {
		return "", fmt.Errorf("template %s: %w", name, err)
	}
	var b strings.Builder
	if err := t.Execute(&b, data); err != nil {
		return "", fmt.Errorf("template %s: %w", name, err)
	}
	return strings.ReplaceAll(b.String(), "<no value>", ""), nil
}

func normalize(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	if json.Unmarshal(b, &out) != nil {
		return v
	}
	return fixNums(out)
}

func fixNums(v any) any {
	switch x := v.(type) {
	case float64:
		if x == float64(int(x)) {
			return int(x)
		}
		return x
	case map[string]any:
		for k, e := range x {
			x[k] = fixNums(e)
		}
		return x
	case []any:
		for i, e := range x {
			x[i] = fixNums(e)
		}
		return x
	}
	return v
}

func extractJSON(s string) (map[string]any, error) {
	m, err := textutil.DecodeJSON[map[string]any](s)
	if errors.Is(err, textutil.ErrNoJSON) {
		return nil, fmt.Errorf("no JSON object in agent output")
	}
	if err != nil {
		return nil, fmt.Errorf("agent output JSON: %w", err)
	}
	return fixNums(m).(map[string]any), nil
}
