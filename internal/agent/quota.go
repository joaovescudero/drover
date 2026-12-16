package agent

import (
	"cmp"
	"regexp"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/textutil"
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

var quotaText = regexp.MustCompile(`(?i)hit your .*limit|usage limit|limit reached`)

func quotaFailure(u *model.Usage, texts ...string) *QuotaError {
	msg := ""
	for _, t := range texts {
		if t = strings.TrimSpace(t); t != "" && quotaText.MatchString(t) {
			msg = t
			break
		}
	}
	if !u.Rejected() && msg == "" {
		return nil
	}
	if msg == "" {
		msg = cmp.Or(trimAll(texts)...)
	}
	qe := &QuotaError{Message: textutil.Truncate(msg, 500)}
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
