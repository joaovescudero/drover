package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/server"
)

const remoteLoginPoll = 2 * time.Second

type remoteLoginOpts struct {
	project, worker, mode string
	out                   io.Writer
	readCode              func() (string, error)
	every                 time.Duration
}

func adminClient() (*client.Client, error) {
	tok := os.Getenv("DROVER_TOKEN")
	if tok == "" {
		return nil, fmt.Errorf("--remote needs DROVER_TOKEN (and DROVER_URL) set to the admin token")
	}
	return client.New(cmp.Or(os.Getenv("DROVER_URL"), "http://"+server.DefaultListen), tok), nil
}

func loginRemoteMain(project, worker, mode string) error {
	c, err := adminClient()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	defer keepTerminal(os.Stdin)()
	return remoteLogin(ctx, c, remoteLoginOpts{project: project, worker: worker, mode: mode, out: os.Stdout,
		readCode: terminalCode(os.Stdin, os.Stdout), every: remoteLoginPoll})
}

func keepTerminal(in *os.File) (restore func()) {
	fd := int(in.Fd())
	state, err := term.GetState(fd)
	if err != nil {
		return func() {}
	}
	return func() { term.Restore(fd, state) }
}

func terminalCode(in *os.File, out io.Writer) func() (string, error) {
	lines := bufio.NewReader(in)
	return func() (string, error) {
		fmt.Fprint(out, "Paste the code: ")
		if term.IsTerminal(int(in.Fd())) {
			b, err := term.ReadPassword(int(in.Fd()))
			fmt.Fprintln(out)
			return string(b), err
		}
		line, err := lines.ReadString('\n')
		if err != nil && line == "" {
			return "", err
		}
		return line, nil
	}
}

func remoteLogin(ctx context.Context, c *client.Client, o remoteLoginOpts) error {
	created, err := c.CreateLogin(ctx, o.worker, o.project, o.mode)
	if err != nil {
		return err
	}
	id := created.LoginID
	fmt.Fprintf(o.out, "waiting for worker %s… (login %s, expires %s)\n", o.worker, id, localTime(created.ExpiresAt))
	cancel := func() error {
		cctx, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		c.CancelLogin(cctx, id)
		return errors.New("interrupted: remote login cancelled")
	}
	codes := make(chan codeRead, 1)
	asked := false
	for {
		l, err := c.Login(ctx, id)
		if ctx.Err() != nil {
			return cancel()
		}
		if err != nil {
			return err
		}
		if l.Final() {
			return remoteLoginDone(o.out, l)
		}
		if l.Status == protocol.LoginAwaitingCode && l.URL != "" && !asked {
			asked = true
			fmt.Fprintf(o.out, "Open this URL, sign in and copy the code:\n\n  %s\n\n", l.URL)
			go func() {
				code, err := o.readCode()
				codes <- codeRead{code, err}
			}()
		}
		select {
		case <-ctx.Done():
			return cancel()
		case r := <-codes:
			if r.err != nil {
				cancel()
				return fmt.Errorf("reading the code: %w", r.err)
			}
			if err := c.SendLoginCode(ctx, id, strings.TrimSpace(r.code)); err != nil {
				if ctx.Err() != nil {
					return cancel()
				}
				if !client.IsConflict(err) {
					fmt.Fprintf(o.out, "code not accepted: %v\n", err)
					go func() {
						code, err := o.readCode()
						codes <- codeRead{code, err}
					}()
				}
				continue
			}
			fmt.Fprintln(o.out, "code sent; waiting for claude…")
		case <-time.After(o.every):
		}
	}
}

type codeRead struct {
	code string
	err  error
}

func remoteLoginDone(out io.Writer, l protocol.RemoteLogin) error {
	if l.Status == protocol.LoginSucceeded {
		fmt.Fprintln(out, "✓ logged in")
		if l.Warning != "" {
			fmt.Fprintln(out, "warning: "+l.Warning)
		}
		return nil
	}
	msg := "✗ " + l.Status
	if l.Error != "" {
		msg += ": " + l.Error
	}
	fmt.Fprintln(out, msg)
	return fmt.Errorf("remote login %s", l.Status)
}

func loginsCLI(ctx context.Context, c *client.Client, w io.Writer, args []string) error {
	var worker, project string
	for i := 0; i+1 < len(args); i += 2 {
		switch args[i] {
		case "-w", "--worker":
			worker = args[i+1]
		case "-p", "--project":
			project = args[i+1]
		default:
			return fmt.Errorf("usage: logins [-w worker] [-p project]")
		}
	}
	if len(args)%2 != 0 {
		return fmt.Errorf("usage: logins [-w worker] [-p project]")
	}
	ls, err := c.Logins(ctx, worker, project)
	if err != nil {
		return err
	}
	fmt.Fprintln(w, "ID\tWORKER\tPROJECT\tMODE\tSTATUS\tERROR\tCREATED")
	for _, l := range ls {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", l.ID, l.Worker, l.Project, l.Mode, l.Status, dash(cmp.Or(l.Error, l.Warning)), localTime(l.CreatedAt))
	}
	return nil
}
