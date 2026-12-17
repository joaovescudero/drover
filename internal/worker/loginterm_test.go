package worker

import (
	"strings"
	"testing"
)

const spikeSetupToken = "\x1b7\x1b[r\x1b8\x1b[?25hWelcome\x1b[9Gto\x1b[12GClaude\x1b[19GCode\r\r\n" +
	"\x1b]11;?\a\x1b[c\x1b[>0q\x1b[?u\x1b]7501;?\a\x1b[c\x1b[2GBrowser\x1b[10Gdidn't\x1b[17Gopen?\r\r\n\r\r\n" +
	"\x1b]8;id=1ko8wum;https://claude.ai/oauth/authorize?code=true&state=abc\ahttps://claude.ai/oauth/authorize?code=true&state=abc\x1b]8;;\a\r\r\n" +
	"\x1b[2GPaste\x1b[8Gcode\x1b[13Ghere\x1b[18Gif\x1b[21Gprompted\r\r\n\x1b[2G>\r\r\n\x1b[3C\x1b[1A\x1b[?25h"

func TestTermText(t *testing.T) {
	text, links := termText([]byte(spikeSetupToken))
	for _, want := range []string{"Welcome to Claude Code", "Browser didn't open?", "Paste code here if prompted"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %q", want, text)
		}
	}
	if strings.ContainsAny(text, "\x1b\r\a") {
		t.Errorf("control bytes left: %q", text)
	}
	if len(links) != 1 || links[0] != "https://claude.ai/oauth/authorize?code=true&state=abc" {
		t.Errorf("links %q", links)
	}
	if got := loginURL(text, links); got != links[0] {
		t.Errorf("url %q", got)
	}
	if text, _ := termText([]byte("a\x1b[1Bb\x1b(B\x0fc\x1b]0;title\x1b\\d\x1b[")); text != "a\nbcd" {
		t.Errorf("mixed %q", text)
	}
}

func TestLoginURL(t *testing.T) {
	trust := "Security guide: https://code.claude.com/docs/en/security\n"
	if got := loginURL(trust, nil); got != "" {
		t.Errorf("docs link taken as login URL: %q", got)
	}
	if got := loginURL(trust+"visit https://claude.ai/oauth/authorize?x=1 now", nil); got != "https://claude.ai/oauth/authorize?x=1" {
		t.Errorf("text url %q", got)
	}
	if got := loginURL("go to https://auth.example.com/oauth/authorize?y\n", nil); got != "https://auth.example.com/oauth/authorize?y" {
		t.Errorf("fallback %q", got)
	}
	if got := loginURL("", []string{"http://claude.ai/x", "https://bad link"}); got != "" {
		t.Errorf("bad links accepted: %q", got)
	}
}

func TestOAuthTokenAndMarkers(t *testing.T) {
	text, _ := termText([]byte("\x1b[2G✓\x1b[4GLong-lived token:\r\r\n\x1b[2Gsk-ant-oat01-AbC_d-123\x1b[K\r\r\n"))
	if got := oauthTokenRe.FindString(text); got != "sk-ant-oat01-AbC_d-123" {
		t.Errorf("token %q", got)
	}
	rejected, _ := termText([]byte("\x1b[1A✘\x1b[4GOAuth error: That code\x1b[27Gwasn't\x1b[34Gaccepted.\r\r\n\x1b[2GPress\x1b[8GEnter\x1b[14Gto\x1b[17Gretry"))
	if !codeRejectedRe.MatchString(rejected) {
		t.Errorf("rejection not detected in %q", rejected)
	}
	short, _ := termText([]byte("✘ That do\x1b[12Gsn't look like the\x1b[31Gfull\x1b[36Gcode."))
	if !codeRejectedRe.MatchString(short) {
		t.Errorf("short code not detected in %q", short)
	}
}

func TestTermBufferKeepsTail(t *testing.T) {
	b := newTermBuffer()
	data := strings.Repeat("x", loginOutputMax) + "TAIL"
	b.copyFrom(strings.NewReader(data))
	if b.mark() != len(data) {
		t.Fatalf("mark %d", b.mark())
	}
	if text, _ := b.text(len(data) - 4); text != "TAIL" {
		t.Fatalf("since mark %q", text)
	}
	if text, _ := b.text(0); len(text) != loginOutputMax || !strings.HasSuffix(text, "TAIL") {
		t.Fatalf("bounded text %d", len(text))
	}
	b.wipe()
	if text, _ := b.text(0); text != "" || b.mark() != len(data) {
		t.Fatalf("after wipe %q %d", text, b.mark())
	}
}

func TestPartialOutputNotAccepted(t *testing.T) {
	cut, links := termText([]byte("\x1b]8;id=x;https://claude.ai/oauth/au\x07"))
	if got := loginURL(cut+"https://claude.ai/oauth/auth", nil); got != "" || len(links) != 1 {
		t.Errorf("unterminated url accepted: %q", got)
	}
	if got := oauthToken("sk-ant-oat01-abc", false); got != "" {
		t.Errorf("unterminated token accepted: %q", got)
	}
	for text, complete := range map[string]bool{"sk-ant-oat01-abc\n": false, "sk-ant-oat01-abc": true} {
		if got := oauthToken(text, complete); got != "sk-ant-oat01-abc" {
			t.Errorf("%q complete=%v: %q", text, complete, got)
		}
	}
}
