//go:build unix

package main

import (
	"io"
	"reflect"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/term"
)

func TestKeepTerminalRestoresEchoDuringPrompt(t *testing.T) {
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Skip("no pty:", err)
	}
	defer ptmx.Close()
	defer tty.Close()
	fd := int(tty.Fd())
	before, err := term.GetState(fd)
	if err != nil {
		t.Fatal(err)
	}
	restore := keepTerminal(tty)
	done := make(chan struct{})
	go func() {
		defer close(done)
		terminalCode(tty, io.Discard)()
	}()
	defer func() {
		io.WriteString(ptmx, "x\r")
		<-done
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if now, err := term.GetState(fd); err != nil {
			t.Fatal(err)
		} else if !reflect.DeepEqual(now, before) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("prompt never turned echo off")
		}
		time.Sleep(10 * time.Millisecond)
	}
	restore()
	if after, _ := term.GetState(fd); !reflect.DeepEqual(after, before) {
		t.Fatal("terminal not restored")
	}
}
