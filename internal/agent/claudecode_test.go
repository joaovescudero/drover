package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/workspace"
)

func TestClaudeCodeAddDirs(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	bin := filepath.Join(dir, "claude")
	script := "#!/bin/sh\nfor a in \"$@\"; do echo \"$a\"; done > '" + argsFile + "'\n" +
		`echo '{"type":"result","subtype":"success","session_id":"s1","result":"done","num_turns":1,"total_cost_usd":0}'` + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	env := (&workspace.Env{}).Clone().Set("PATH", os.Getenv("PATH"))
	c := &ClaudeCode{cfg: config.AIConfig{Binary: bin, PermissionMode: "acceptEdits"}, env: env, redact: func(s string) string { return s }}
	res, err := c.Run(context.Background(), Request{Prompt: "hi", Dir: dir, AddDirs: []string{"/tmp/att/run1", "/x"}}, nil)
	if err != nil || res.Output != "done" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	b, _ := os.ReadFile(argsFile)
	if !strings.Contains(string(b), "--add-dir\n/tmp/att/run1\n--add-dir\n/x\n") {
		t.Fatalf("args:\n%s", b)
	}
}

func runFakeClaude(t *testing.T, body string, redact func(string) string) error {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if redact == nil {
		redact = func(s string) string { return s }
	}
	env := (&workspace.Env{}).Clone().Set("PATH", os.Getenv("PATH"))
	c := &ClaudeCode{cfg: config.AIConfig{Binary: bin, PermissionMode: "acceptEdits"}, env: env, redact: redact}
	_, err := c.Run(context.Background(), Request{Prompt: "hi", Dir: dir}, nil)
	return err
}

func TestClaudeCodeExitKeepsErrorResult(t *testing.T) {
	err := runFakeClaude(t, `echo '{"type":"result","subtype":"error_during_execution","is_error":true,"result":"API Error: 529 Overloaded"}'
exit 1`, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	for _, want := range []string{"claude exited: exit status 1", "error_during_execution", "API Error: 529 Overloaded"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err, want)
		}
	}
}

func TestClaudeCodeExitKeepsPlainStdout(t *testing.T) {
	err := runFakeClaude(t, "echo 'Error: invalid model'\nexit 1", nil)
	if err == nil || !strings.Contains(err.Error(), "claude exited: exit status 1") || !strings.Contains(err.Error(), "Error: invalid model") {
		t.Fatalf("err=%v", err)
	}
}

func TestClaudeCodeExitStderrOnly(t *testing.T) {
	err := runFakeClaude(t, "echo 'boom on stderr' >&2\nexit 1", nil)
	if err == nil || !strings.Contains(err.Error(), "claude exited: exit status 1: boom on stderr") {
		t.Fatalf("err=%v", err)
	}
}

func TestClaudeCodeExitStderrAndResult(t *testing.T) {
	err := runFakeClaude(t, `echo 'warn' >&2
echo '{"type":"result","subtype":"error_max_turns","is_error":true,"result":"too many turns"}'
exit 1`, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	i, j := strings.Index(msg, "warn"), strings.Index(msg, "too many turns")
	if i < 0 || j < 0 || i > j || !strings.Contains(msg, "error_max_turns") {
		t.Fatalf("err=%v", err)
	}
}

func TestClaudeCodeExitNoOutput(t *testing.T) {
	err := runFakeClaude(t, "exit 1", nil)
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	if strings.HasSuffix(msg, ": ") || !strings.Contains(msg, "no output") || !strings.HasPrefix(msg, "claude exited: exit status 1") {
		t.Fatalf("err=%q", msg)
	}
}

func TestClaudeCodeExitSuccessResultNotDumped(t *testing.T) {
	err := runFakeClaude(t, `echo '{"type":"result","subtype":"success","is_error":false,"result":"the whole agent answer"}'
exit 1`, nil)
	if err == nil || strings.Contains(err.Error(), "the whole agent answer") {
		t.Fatalf("err=%v", err)
	}
}

func TestClaudeCodeExitRedacts(t *testing.T) {
	redact := func(s string) string { return strings.ReplaceAll(s, "s3cr3t", "***") }
	err := runFakeClaude(t, `echo '{"type":"result","subtype":"error_during_execution","is_error":true,"result":"leaked s3cr3t"}'
echo 'plain s3cr3t'
exit 1`, redact)
	if err == nil || strings.Contains(err.Error(), "s3cr3t") || !strings.Contains(err.Error(), "leaked ***") {
		t.Fatalf("err=%v", err)
	}
}

func TestClaudeCodeReportedErrorRedacts(t *testing.T) {
	redact := func(s string) string { return strings.ReplaceAll(s, "s3cr3t", "***") }
	err := runFakeClaude(t, `echo '{"type":"result","subtype":"error_during_execution","is_error":true,"result":"leaked s3cr3t"}'`, redact)
	if err == nil || !strings.HasPrefix(err.Error(), "agent reported error:") || strings.Contains(err.Error(), "s3cr3t") {
		t.Fatalf("err=%v", err)
	}
}

func TestClaudeCodeQuotaRejected(t *testing.T) {
	err := runFakeClaude(t, `echo '{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1796403000,"rateLimitType":"five_hour"}}'
echo '{"type":"result","subtype":"success","is_error":true,"result":"You'"'"'ve hit your 5-hour limit · resets 1:50pm (America/Sao_Paulo)"}'
exit 1`, nil)
	qe, ok := errors.AsType[*QuotaError](err)
	if !ok {
		t.Fatalf("err=%v, want QuotaError", err)
	}
	if qe.Window != "five_hour" || !qe.ResetsAt.Equal(time.Unix(1796403000, 0)) {
		t.Errorf("qe=%+v", qe)
	}
	if !strings.Contains(err.Error(), "claude quota exhausted (five_hour), resets 2026-12-04T16:50:00Z") || !strings.Contains(err.Error(), "hit your 5-hour limit") {
		t.Errorf("msg=%q", err)
	}
}

func TestClaudeCodeQuotaTextOnly(t *testing.T) {
	redact := func(s string) string { return strings.ReplaceAll(s, "s3cr3t", "***") }
	err := runFakeClaude(t, `echo '{"type":"result","subtype":"success","is_error":true,"result":"You'"'"'ve hit your 5-hour limit s3cr3t"}'
exit 1`, redact)
	qe, ok := errors.AsType[*QuotaError](err)
	if !ok || !qe.ResetsAt.IsZero() || strings.Contains(err.Error(), "s3cr3t") {
		t.Fatalf("err=%v", err)
	}
	if err := runFakeClaude(t, "echo 'Claude AI usage limit reached|1796403000' >&2\nexit 1", nil); !isQuota(err) {
		t.Fatalf("stderr: err=%v", err)
	}
}

func TestClaudeCodeQuotaNotOnSuccess(t *testing.T) {
	err := runFakeClaude(t, `echo '{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning","resetsAt":1796403000,"rateLimitType":"five_hour"}}'
echo '{"type":"result","subtype":"success","is_error":false,"result":"raised the usage limit; you hit your rate limit check"}'`, nil)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if err := runFakeClaude(t, `echo '{"type":"result","subtype":"error_during_execution","is_error":true,"result":"API Error: 529 Overloaded"}'
exit 1`, nil); err == nil || isQuota(err) {
		t.Fatalf("plain error: err=%v", err)
	}
}

func TestAgentTimeoutErr(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 5\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := (&workspace.Env{}).Clone().Set("PATH", os.Getenv("PATH"))
	redact := func(s string) string { return s }
	runners := map[string]Runner{
		"claude":  &ClaudeCode{cfg: config.AIConfig{Binary: bin, PermissionMode: "acceptEdits"}, env: env, redact: redact},
		"command": &Command{cfg: config.AIConfig{Command: []string{bin}}, env: env, redact: redact},
	}
	for name, r := range runners {
		_, err := r.Run(context.Background(), Request{Prompt: "hi", Dir: dir, Timeout: 100 * time.Millisecond}, nil)
		if !errors.Is(err, ErrTimeout) || !strings.Contains(fmt.Sprint(err), "agent timed out after 100ms") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestCommandWorkspaceVar(t *testing.T) {
	dir := t.TempDir()
	env := (&workspace.Env{}).Clone().Set("PATH", os.Getenv("PATH"))
	c := &Command{cfg: config.AIConfig{Command: []string{"sh", "-c", "echo $" + WorkspaceVar}}, env: env,
		redact: func(s string) string { return s }}
	res, err := c.Run(context.Background(), Request{Prompt: "hi", Dir: dir}, nil)
	if err != nil || res.Output != dir {
		t.Fatalf("output = %q, err = %v; want %s", res.Output, err, dir)
	}
}

func fakeClaudeRunner(t *testing.T, body string) (*ClaudeCode, string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := (&workspace.Env{}).Clone().Set("PATH", os.Getenv("PATH"))
	return &ClaudeCode{cfg: config.AIConfig{Binary: bin, PermissionMode: "acceptEdits"}, env: env,
		redact: func(s string) string { return s }}, dir
}

const lingerAfterResult = `echo '{"type":"assistant","message":{"content":[{"type":"text","text":"working"}]}}'
echo '{"type":"result","subtype":"success","result":"blocked: no simulator","num_turns":3,"total_cost_usd":1.5}'
exec sleep 30`

func TestClaudeCodeWaitsForWokenAgent(t *testing.T) {
	c, dir := fakeClaudeRunner(t, `echo '{"type":"result","subtype":"success","result":"waiting for the gate"}'
sleep 1
echo '{"type":"assistant","message":{"content":[{"type":"text","text":"gate green"}]}}'
echo '{"type":"result","subtype":"success","result":"{\\"status\\":\\"done\\"}","num_turns":5}'`)
	res, err := c.Run(context.Background(), Request{Prompt: "hi", Dir: dir, Timeout: 20 * time.Second}, nil)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.Output != `{"status":"done"}` || res.Turns != 5 {
		t.Errorf("res = %+v", res)
	}
}

func TestClaudeCodeTimeoutAfterResultKeepsResult(t *testing.T) {
	c, dir := fakeClaudeRunner(t, lingerAfterResult)
	res, err := c.Run(context.Background(), Request{Prompt: "hi", Dir: dir, Timeout: 300 * time.Millisecond}, nil)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.Output != "blocked: no simulator" || !res.KeptAtDeadline {
		t.Errorf("output = %q kept = %v", res.Output, res.KeptAtDeadline)
	}
}

func TestClaudeCodeTimeoutAfterResumedWork(t *testing.T) {
	c, dir := fakeClaudeRunner(t, `echo '{"type":"result","subtype":"success","result":"first"}'
echo '{"type":"assistant","message":{"content":[{"type":"text","text":"tests finished, fixing"}]}}'
exec sleep 30`)
	_, err := c.Run(context.Background(), Request{Prompt: "hi", Dir: dir, Timeout: 300 * time.Millisecond}, nil)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
}

func isQuota(err error) bool {
	_, ok := errors.AsType[*QuotaError](err)
	return ok
}
