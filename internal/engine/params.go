package engine

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

type params struct {
	m       map[string]any
	err     error
	jump    string
	resumed bool
}

func (w *params) invalid(k, want string) {
	if w.err == nil {
		w.err = fmt.Errorf("with.%s: %q is not %s", k, asString(w.m[k]), want)
	}
}

func asString(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

func str(w *params, k, def string) string {
	if s := asString(w.m[k]); s != "" {
		return s
	}
	return def
}

func oneOf(w *params, k string, allowed ...string) string {
	s := str(w, k, allowed[0])
	if slices.Contains(allowed, s) {
		return s
	}
	w.invalid(k, "one of "+strings.Join(allowed, ", "))
	return allowed[0]
}

func num(w *params, k string, def int) int {
	switch v := w.m[k].(type) {
	case nil:
		return def
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		if v == math.Trunc(v) {
			return int(v)
		}
	case string:
		if v == "" {
			return def
		}
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	w.invalid(k, "a whole number")
	return def
}

func bl(w *params, k string, def bool) bool {
	switch v := w.m[k].(type) {
	case nil:
		return def
	case bool:
		return v
	case string:
		if v == "" {
			return def
		}
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	w.invalid(k, "true or false")
	return def
}

func dur(w *params, k string, def time.Duration) time.Duration {
	s := asString(w.m[k])
	if s == "" {
		return def
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		w.invalid(k, "a duration (like 90s, 30m or 1h)")
		return def
	}
	return d
}

func strList(w *params, k string) []string {
	switch v := w.m[k].(type) {
	case []any:
		out := make([]string, 0, len(v))
		for _, x := range v {
			out = append(out, fmt.Sprint(x))
		}
		return out
	case string:
		if v == "" {
			return nil
		}
		return strings.Split(v, ",")
	}
	return nil
}

func mapOf(w *params, k string) map[string]any {
	m, _ := w.m[k].(map[string]any)
	return m
}
