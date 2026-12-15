package engine

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"text/template"
)

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

func slug(s string) string {
	s = strings.ToLower(s)
	s = strings.NewReplacer("á", "a", "à", "a", "ã", "a", "â", "a", "é", "e", "ê", "e", "í", "i",
		"ó", "o", "ô", "o", "õ", "o", "ú", "u", "ç", "c").Replace(s)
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
		if len(s) <= n {
			return s
		}
		return s[:n]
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
	"len0": func(v any) int { // len that tolerates nil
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

// joinAny joins a list from step outputs; a missing output (nil) is "".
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

// render executes a Go text/template against data. Missing keys render as
// empty instead of "<no value>".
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

// normalize round-trips a value through JSON and turns integral floats into
// ints, so templates can compare `gt .Steps.x.count 0` after persistence.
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

// extractJSON returns the agent's JSON object. It prefers the last
// ```json block, then any complete object in the text. Parsing uses a JSON
// decoder from the opening brace instead of looking for the closing fence,
// because string values (specs, code suggestions) often contain ``` fences.
func extractJSON(s string) (map[string]any, error) {
	var starts []int
	for i := strings.LastIndex(s, "```json"); i >= 0; i = strings.LastIndex(s[:i], "```json") {
		if j := strings.Index(s[i:], "{"); j >= 0 {
			starts = append(starts, i+j)
		}
	}
	for i := 0; i < len(s); i++ {
		if s[i] == '{' {
			starts = append(starts, i)
		}
	}
	var firstErr error
	for _, i := range starts {
		var m map[string]any
		if err := json.NewDecoder(strings.NewReader(s[i:])).Decode(&m); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		return fixNums(m).(map[string]any), nil
	}
	if firstErr != nil {
		return nil, fmt.Errorf("agent output JSON: %w", firstErr)
	}
	return nil, fmt.Errorf("no JSON object in agent output")
}
