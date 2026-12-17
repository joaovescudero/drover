package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/clock"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/procgroup"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/workspace"
)

const (
	loginTermCols   = 4096
	loginTermRows   = 50
	oauthTokenKey   = "CLAUDE_OAUTH_TOKEN"
	oauthTokenRef   = "secret:" + oauthTokenKey
	loginKeyDelay   = 200 * time.Millisecond
	loginPollPause  = 2 * time.Second
	loginCredsCheck = 500 * time.Millisecond
	loginDrain      = 2 * time.Second
)

const (
	loginMsgNoConfig     = "project config not loaded on worker"
	loginMsgUnsupported  = "remote login not supported on windows"
	loginMsgStart        = "could not start claude"
	loginMsgNoURL        = "no login URL from claude"
	loginMsgRejected     = "authorization code rejected or expired"
	loginMsgNoToken      = "no token in claude output"
	loginMsgNotConfirmed = "login not confirmed by claude"
	loginMsgTimeout      = "timed out"
	loginMsgCancelled    = "cancelled"
	loginMsgExpired      = "expired"
	loginMsgEnv          = "could not write the project .env"
	loginWarnOAuthRef    = "set ai.oauth_token: " + oauthTokenRef + " in project.yaml to use this token"
)

var errLoginUnsupported = errors.New(loginMsgUnsupported)

type loginLimits struct {
	url, total, grace time.Duration
}

func defaultLoginLimits() loginLimits {
	return loginLimits{url: time.Minute, total: protocol.LoginTimeout, grace: 5 * time.Second}
}

func (w *Worker) syncLogins(ctx context.Context, jobs []protocol.LoginJob) {
	for _, j := range jobs {
		w.mu.Lock()
		if w.logins[j.ID] {
			w.mu.Unlock()
			continue
		}
		w.logins[j.ID] = true
		w.mu.Unlock()
		go func() {
			defer func() {
				w.mu.Lock()
				delete(w.logins, j.ID)
				w.mu.Unlock()
			}()
			w.runLogin(ctx, j)
		}()
	}
}

func (w *Worker) runLogin(ctx context.Context, j protocol.LoginJob) {
	log := w.log.With("login", j.ID, "project", j.Project, "mode", j.Mode)
	sctx, cancel := context.WithTimeout(ctx, resultTimeout)
	err := w.api.StartLogin(sctx, j.ID)
	cancel()
	if err != nil {
		if client.IsConflict(err) {
			log.Info("remote login already started; skipped")
		} else if ctx.Err() == nil {
			log.Warn("remote login start failed", "err", w.redactFor(j.Project, err.Error()))
		}
		return
	}
	log.Info("remote login started", "status", protocol.LoginStarting)
	lctx, stop := context.WithTimeout(ctx, w.loginLim.total)
	defer stop()
	s := &loginSession{w: w, job: j, log: log, polls: make(chan protocol.LoginPoll, 1)}
	go s.poll(lctx)
	ok, msg, warn := s.run(lctx)
	if ctx.Err() != nil {
		log.Info("worker stopping; remote login abandoned")
		return
	}
	msg = secrets.Mask(w.redactFor(j.Project, msg), s.code, s.token)
	s.code, s.token = "", ""
	res := protocol.LoginResult{OK: ok, Error: msg, Warning: warn}
	if err := deliver(ctx, w.api, log, client.LoginResultPath(j.ID), res, resultAttempts, w.cfg.ResultBackoff); err != nil && !client.IsConflict(err) {
		log.Warn("remote login result not delivered", "err", w.redactFor(j.Project, err.Error()))
	}
	status := protocol.LoginSucceeded
	if !ok {
		status = protocol.LoginFailed
	}
	log.Info("remote login finished", "status", status, "error", msg)
}

type loginSession struct {
	w     *Worker
	job   protocol.LoginJob
	log   *slog.Logger
	polls chan protocol.LoginPoll
	proc  *loginProc
	code  string
	token string
}

func (s *loginSession) poll(ctx context.Context) {
	for ctx.Err() == nil {
		p, err := s.w.api.PollLogin(ctx, s.job.ID)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			var se *client.StatusError
			if errors.As(err, &se) && (se.Code == http.StatusForbidden || se.Code == http.StatusNotFound) {
				p = protocol.LoginPoll{Status: protocol.LoginCancelled}
			} else {
				clock.Sleep(ctx, loginPollPause)
				continue
			}
		}
		if p.Code == "" && protocol.LoginActive(p.Status) {
			continue
		}
		select {
		case s.polls <- p:
		case <-ctx.Done():
			return
		}
		if p.Code == "" {
			return
		}
	}
}

type loginProc struct {
	cmd  *exec.Cmd
	tty  *os.File
	out  *termBuffer
	done chan struct{}
}

func (p *loginProc) write(s string) error {
	_, err := io.WriteString(p.tty, s)
	return err
}

func (p *loginProc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *loginProc) exitMsg() string {
	if p.cmd.ProcessState == nil {
		return loginMsgNotConfirmed
	}
	return fmt.Sprintf("claude exited with status %d", p.cmd.ProcessState.ExitCode())
}

func startLoginProc(c *exec.Cmd) (*loginProc, error) {
	tty, err := startPTY(c)
	if err != nil {
		return nil, err
	}
	p := &loginProc{cmd: c, tty: tty, out: newTermBuffer(), done: make(chan struct{})}
	go p.out.copyFrom(tty)
	go func() {
		c.Wait()
		close(p.done)
	}()
	return p, nil
}

func (p *loginProc) stop(grace time.Duration) {
	if !p.exited() {
		procgroup.Stop(p.cmd, p.done, grace)
	}
	p.tty.Close()
	p.out.drain(loginDrain)
	p.out.wipe()
}

func (s *loginSession) fail(ctx context.Context, msg string) (bool, string, string) {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		msg = loginMsgTimeout
	}
	return false, msg, ""
}

func pollFailure(p protocol.LoginPoll) string {
	if p.Status == protocol.LoginExpired {
		return loginMsgExpired
	}
	return loginMsgCancelled
}

func (s *loginSession) run(ctx context.Context) (bool, string, string) {
	b := s.w.bundle(s.job.Project)
	if b == nil || b.Project.AI.Provider != config.ProviderClaudeCode {
		return false, loginMsgNoConfig, ""
	}
	args := []string{"setup-token"}
	if s.job.Mode == protocol.LoginModeLogin {
		args = []string{"/login"}
	}
	c, cfgDir, err := agent.LoginCommand(b.Project.AI, workspace.NewLayout(s.w.cfg.DataDir, s.job.Project), args...)
	if err != nil {
		return false, loginMsgStart, ""
	}
	c.Dir = cfgDir
	p, err := startLoginProc(c)
	if errors.Is(err, errLoginUnsupported) {
		return false, loginMsgUnsupported, ""
	}
	if err != nil {
		s.log.Warn("remote login: claude did not start", "err", s.w.redactFor(s.job.Project, err.Error()))
		return false, loginMsgStart, ""
	}
	s.proc = p
	defer p.stop(s.w.loginLim.grace)
	if msg := s.awaitURL(ctx); msg != "" {
		return s.fail(ctx, msg)
	}
	if msg := s.awaitCode(ctx); msg != "" {
		return s.fail(ctx, msg)
	}
	mark := p.out.mark()
	if err := p.write(s.code + "\r"); err != nil {
		return s.fail(ctx, p.exitMsg())
	}
	s.log.Info("remote login code passed to claude", "status", protocol.LoginVerifying)
	if s.job.Mode == protocol.LoginModeLogin {
		return s.finishLogin(ctx, mark, filepath.Join(cfgDir, ".credentials.json"))
	}
	return s.finishSetupToken(ctx, b, mark)
}

func (s *loginSession) awaitURL(ctx context.Context) string {
	p := s.proc
	deadline := time.NewTimer(s.w.loginLim.url)
	defer deadline.Stop()
	trusted, method := false, false
	for {
		text, links := p.out.text(0)
		if u := loginURL(text, links); u != "" {
			err := deliver(ctx, s.w.api, s.log, client.Pathf("/api/worker/logins/%s/url", s.job.ID), protocol.LoginURL{URL: u}, resultAttempts, s.w.cfg.ResultBackoff)
			if err != nil {
				if client.IsConflict(err) {
					return loginMsgCancelled
				}
				return loginMsgNoURL
			}
			s.log.Info("remote login URL sent", "status", protocol.LoginAwaitingCode)
			return ""
		}
		if p.exited() {
			return loginMsgNoURL
		}
		if s.job.Mode == protocol.LoginModeLogin {
			if !trusted && trustPromptRe.MatchString(text) {
				trusted = true
				p.write("\x1b[B")
				clock.Sleep(ctx, loginKeyDelay)
				p.write("\r")
			} else if !method && loginMethodRe.MatchString(text) {
				method = true
				p.write("\r")
			}
		}
		select {
		case <-p.out.changed:
		case <-p.done:
			p.out.drain(loginDrain)
		case <-deadline.C:
			return loginMsgNoURL
		case <-ctx.Done():
			return loginMsgTimeout
		case poll := <-s.polls:
			return pollFailure(poll)
		}
	}
}

func (s *loginSession) awaitCode(ctx context.Context) string {
	p := s.proc
	for {
		select {
		case poll := <-s.polls:
			if poll.Code != "" {
				s.code = poll.Code
				return ""
			}
			return pollFailure(poll)
		case <-p.done:
			return p.exitMsg()
		case <-ctx.Done():
			return loginMsgTimeout
		}
	}
}

func (s *loginSession) watch(ctx context.Context, mark int, check func(text string, exited bool) bool) (bool, string) {
	p := s.proc
	tick := time.NewTicker(loginCredsCheck)
	defer tick.Stop()
	exited := false
	for {
		text, _ := p.out.text(mark)
		if check(text, exited) {
			return true, ""
		}
		if codeRejectedRe.MatchString(text) {
			return false, loginMsgRejected
		}
		if exited {
			return false, ""
		}
		select {
		case <-p.out.changed:
		case <-tick.C:
		case <-p.done:
			p.out.drain(loginDrain)
			exited = true
		case <-ctx.Done():
			return false, loginMsgTimeout
		case poll := <-s.polls:
			return false, pollFailure(poll)
		}
	}
}

func (s *loginSession) finishSetupToken(ctx context.Context, b *config.Bundle, mark int) (bool, string, string) {
	found, msg := s.watch(ctx, mark, func(text string, exited bool) bool {
		s.token = oauthToken(text, exited)
		return s.token != ""
	})
	if !found {
		if msg == "" {
			msg = loginMsgNoToken
			if s.proc.cmd.ProcessState != nil && s.proc.cmd.ProcessState.ExitCode() != 0 {
				msg = s.proc.exitMsg()
			}
		}
		return s.fail(ctx, msg)
	}
	s.proc.out.wipe()
	if err := s.w.storeOAuthToken(s.job.Project, s.token); err != nil {
		s.log.Warn("remote login: .env not written", "err", secrets.Mask(s.w.redactFor(s.job.Project, err.Error()), s.token))
		return false, loginMsgEnv, ""
	}
	if _, err := s.w.loadSecrets(s.job.Project); err != nil {
		s.log.Warn("remote login: secrets not reloaded", "err", secrets.Mask(err.Error(), s.token))
	}
	warn := ""
	if b.Project.AI.OAuthToken != oauthTokenRef {
		warn = loginWarnOAuthRef
	}
	return true, "", warn
}

func (w *Worker) storeOAuthToken(project, token string) error {
	existing, err := os.ReadFile(secrets.File(w.cfg.DataDir, project))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	line := []byte(oauthTokenKey + "=" + token + "\n")
	merged := secrets.Merge(existing, line)
	err = secrets.WriteFile(w.cfg.DataDir, project, merged)
	clear(existing)
	clear(line)
	clear(merged)
	return err
}

func credsStamp(path string) string {
	st, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d/%d", st.ModTime().UnixNano(), st.Size())
}

func (s *loginSession) finishLogin(ctx context.Context, mark int, creds string) (bool, string, string) {
	before := credsStamp(creds)
	ok, msg := s.watch(ctx, mark, func(text string, _ bool) bool {
		if loginOKRe.MatchString(text) {
			return true
		}
		now := credsStamp(creds)
		return now != "" && now != before
	})
	if !ok {
		if msg == "" {
			msg = loginMsgNotConfirmed
			if s.proc.cmd.ProcessState != nil && s.proc.cmd.ProcessState.ExitCode() != 0 {
				msg = s.proc.exitMsg()
			}
		}
		return s.fail(ctx, msg)
	}
	s.proc.write("/exit\r")
	select {
	case <-s.proc.done:
	case <-time.After(s.w.loginLim.grace):
	case <-ctx.Done():
	}
	return true, "", ""
}
