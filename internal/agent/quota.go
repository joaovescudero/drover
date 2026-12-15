package agent

import (
	"errors"
	"regexp"
	"strings"
	"time"
)

type QuotaError struct {
	Window   string
	ResetsAt time.Time
	Message  string
}

func (e *QuotaError) Error() string {
	var b strings.Builder
	b.WriteString("claude quota exhausted")
	if e.Window != "" {
		b.WriteString(" (" + e.Window + ")")
	}
	if !e.ResetsAt.IsZero() {
		b.WriteString(", resets " + e.ResetsAt.UTC().Format(time.RFC3339))
	}
	if e.Message != "" {
		b.WriteString(": " + e.Message)
	}
	return b.String()
}

func IsQuota(err error) bool {
	var qe *QuotaError
	return errors.As(err, &qe)
}

func AsQuota(err error) (*QuotaError, bool) {
	var qe *QuotaError
	ok := errors.As(err, &qe)
	return qe, ok
}

var quotaText = regexp.MustCompile(`(?i)hit your .*limit|usage limit|limit reached`)

func quotaFailure(u *Usage, texts ...string) *QuotaError {
	msg := ""
	for _, t := range texts {
		if t = strings.TrimSpace(t); t != "" && quotaText.MatchString(t) {
			msg = t
			break
		}
	}
	rejected := u != nil && u.Status == "rejected"
	if !rejected && msg == "" {
		return nil
	}
	if msg == "" {
		msg = firstNonEmpty(trimAll(texts)...)
	}
	qe := &QuotaError{Message: truncate(msg, 500)}
	if u != nil {
		qe.Window, qe.ResetsAt = u.Window, u.ResetsAt
	}
	return qe
}

func trimAll(v []string) []string {
	out := make([]string, len(v))
	for i, s := range v {
		out[i] = strings.TrimSpace(s)
	}
	return out
}
