package textutil

import (
	"encoding/json"
	"errors"
	"strings"
)

var ErrNoJSON = errors.New("no JSON in text")

func DecodeJSON[T any](s string) (T, error) {
	var starts []int
	for i := strings.LastIndex(s, "```json"); i >= 0; i = strings.LastIndex(s[:i], "```json") {
		if j := strings.IndexAny(s[i:], "{["); j >= 0 {
			starts = append(starts, i+j)
		}
	}
	for i := 0; i < len(s); i++ {
		if s[i] == '{' || s[i] == '[' {
			starts = append(starts, i)
		}
	}
	var firstErr error
	for _, i := range starts {
		var v T
		if err := json.NewDecoder(strings.NewReader(s[i:])).Decode(&v); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		return v, nil
	}
	var zero T
	if firstErr != nil {
		return zero, firstErr
	}
	return zero, ErrNoJSON
}
