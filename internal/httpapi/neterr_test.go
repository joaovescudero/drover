package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"testing"
)

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return false }

func TestIsNetworkTyped(t *testing.T) {
	typed := map[string]error{
		"deadline":   context.DeadlineExceeded,
		"eof":        io.EOF,
		"unexpected": io.ErrUnexpectedEOF,
		"dns":        &net.DNSError{Err: "no such host", Name: "x", IsNotFound: true},
		"dial":       &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")},
		"read":       &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")},
		"write":      &net.OpError{Op: "write", Net: "tcp", Err: errors.New("broken pipe")},
		"timeout":    timeoutErr{},
	}
	for name, err := range typed {
		for form, e := range map[string]error{
			"bare":    err,
			"wrapped": fmt.Errorf("GET /x: %w", err),
			"url":     &url.Error{Op: "Get", URL: "http://x", Err: err},
		} {
			if !IsNetwork(e) {
				t.Errorf("%s/%s: IsNetwork(%v) = false", name, form, e)
			}
		}
	}
}

func TestIsNetworkUntyped(t *testing.T) {
	for _, err := range []error{
		nil,
		errors.New("dial tcp: lookup x: no such host"),
		errors.New("dial tcp 127.0.0.1:1: connect: connection refused"),
		errors.New("read tcp: connection reset by peer"),
		errors.New("dial tcp: i/o timeout"),
		errors.New("connect: network is unreachable"),
		errors.New("net/http: request canceled (Client.Timeout exceeded while awaiting headers)"),
		fmt.Errorf("wrapped: %v", &net.DNSError{Err: "no such host", Name: "x"}),
		&net.OpError{Op: "close", Net: "tcp", Err: errors.New("closed")},
		&APIError{Method: "GET", Path: "/x", Status: 503},
	} {
		if IsNetwork(err) {
			t.Errorf("IsNetwork(%v) = true", err)
		}
	}
}
