package worker

import (
	"io"
	"regexp"
	"strings"
	"sync"
	"time"
)

const loginOutputMax = 256 << 10

var (
	claudeURLRe    = regexp.MustCompile(`https://claude\.ai/\S+`)
	anyURLRe       = regexp.MustCompile(`https://[^\s]+`)
	endedURLRe     = regexp.MustCompile(`(https://\S+)\s`)
	oauthTokenRe   = regexp.MustCompile(`sk-ant-oat01-[A-Za-z0-9_-]+`)
	codeRejectedRe = regexp.MustCompile(`(?i)oauth error|wasn't accepted|full code|invalid code|press enter to retry`)
	loginOKRe      = regexp.MustCompile(`(?i)login successful|logged in successfully|successfully logged in`)
	trustPromptRe  = regexp.MustCompile(`(?i)trust this folder`)
	loginMethodRe  = regexp.MustCompile(`(?i)select login method`)
)

func termText(raw []byte) (string, []string) {
	var b strings.Builder
	var links []string
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case c == 0x1b:
			i = skipEscape(raw, i, &b, &links)
		case c == '\n' || c == '\t':
			b.WriteByte(c)
		case c < 0x20 || c == 0x7f:
		default:
			b.WriteByte(c)
		}
	}
	return b.String(), links
}

func skipEscape(raw []byte, i int, b *strings.Builder, links *[]string) int {
	if i+1 >= len(raw) {
		return len(raw)
	}
	switch raw[i+1] {
	case '[':
		j := i + 2
		for j < len(raw) && (raw[j] < 0x40 || raw[j] > 0x7e) {
			j++
		}
		if j >= len(raw) {
			return len(raw)
		}
		switch raw[j] {
		case 'G', 'C':
			b.WriteByte(' ')
		case 'A', 'B', 'E', 'F', 'H', 'd', 'f':
			b.WriteByte('\n')
		}
		return j
	case ']', 'P', 'X', '^', '_':
		j := i + 2
		for j < len(raw) {
			if raw[j] == 0x07 {
				break
			}
			if raw[j] == 0x1b && j+1 < len(raw) && raw[j+1] == '\\' {
				break
			}
			j++
		}
		if j >= len(raw) {
			return len(raw)
		}
		if raw[i+1] == ']' {
			if parts := strings.SplitN(string(raw[i+2:j]), ";", 3); len(parts) == 3 && parts[0] == "8" && parts[2] != "" {
				*links = append(*links, parts[2])
			}
		}
		if raw[j] == 0x1b {
			j++
		}
		return j
	default:
		j := i + 1
		for j < len(raw) && raw[j] >= 0x20 && raw[j] <= 0x2f {
			j++
		}
		return j
	}
}

func loginURL(text string, links []string) string {
	var cands []string
	for _, l := range links {
		if !strings.ContainsAny(l, " \t\n") {
			cands = append(cands, l)
		}
	}
	for _, m := range endedURLRe.FindAllStringSubmatch(text, -1) {
		cands = append(cands, m[1])
	}
	for _, c := range cands {
		if u := claudeURLRe.FindString(c); u == c {
			return c
		}
	}
	for _, c := range cands {
		if anyURLRe.FindString(c) == c && strings.Contains(strings.ToLower(c), "oauth") {
			return c
		}
	}
	return ""
}

func oauthToken(text string, complete bool) string {
	loc := oauthTokenRe.FindStringIndex(text)
	if loc == nil || (loc[1] == len(text) && !complete) {
		return ""
	}
	return text[loc[0]:loc[1]]
}

type termBuffer struct {
	mu      sync.Mutex
	raw     []byte
	dropped int
	changed chan struct{}
	closed  chan struct{}
}

func newTermBuffer() *termBuffer {
	return &termBuffer{changed: make(chan struct{}, 1), closed: make(chan struct{})}
}

func (t *termBuffer) copyFrom(r io.Reader) {
	defer close(t.closed)
	buf := make([]byte, 4096)
	defer clear(buf)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			t.mu.Lock()
			t.raw = append(t.raw, buf[:n]...)
			if over := len(t.raw) - loginOutputMax; over > 0 {
				kept := append([]byte(nil), t.raw[over:]...)
				clear(t.raw)
				t.raw, t.dropped = kept, t.dropped+over
			}
			t.mu.Unlock()
			select {
			case t.changed <- struct{}{}:
			default:
			}
		}
		if err != nil {
			return
		}
	}
}

func (t *termBuffer) mark() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.dropped + len(t.raw)
}

func (t *termBuffer) text(since int) (string, []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	start := min(max(since-t.dropped, 0), len(t.raw))
	return termText(t.raw[start:])
}

func (t *termBuffer) wipe() {
	t.mu.Lock()
	defer t.mu.Unlock()
	clear(t.raw)
	t.dropped += len(t.raw)
	t.raw = t.raw[:0]
}

func (t *termBuffer) drain(d time.Duration) {
	select {
	case <-t.closed:
	case <-time.After(d):
	}
}
