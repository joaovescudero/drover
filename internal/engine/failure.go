package engine

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/httpapi"
	"github.com/joaovescudero/drover/internal/protocol"
)

var ErrCancelled = errors.New("run cancelled")

type stepFailure struct {
	err     error
	blocked bool
	env     bool
}

func (e *stepFailure) Error() string { return e.err.Error() }
func (e *stepFailure) Unwrap() error { return e.err }

func failf(format string, a ...any) error {
	return &stepFailure{err: fmt.Errorf(format, a...)}
}

func blockedf(format string, a ...any) error {
	return &stepFailure{err: fmt.Errorf(format, a...), blocked: true}
}

const transientRetries = 4

func isTransient(err error) bool {
	if err == nil || errors.Is(err, ErrCancelled) {
		return false
	}
	var sf *stepFailure
	if errors.As(err, &sf) {
		return false
	}
	if ae, ok := errors.AsType[*httpapi.APIError](err); ok {
		return ae.Status >= http.StatusBadGateway && ae.Status <= http.StatusGatewayTimeout
	}
	if httpapi.IsNetwork(err) {
		return true
	}
	m := strings.ToLower(err.Error())
	for _, s := range transientPatterns {
		if strings.Contains(m, s) {
			return true
		}
	}
	return (strings.Contains(m, "ssl_read") || strings.Contains(m, "ssl_connect")) && strings.Contains(m, "syscall")
}

var transientPatterns = []string{
	"connection reset", "network is unreachable", "network is down", "temporary failure in name resolution",
	"http 502", "http 503", "http 504",
	"rpc failed", "the remote end hung up unexpectedly", "unexpected disconnect while reading sideband packet",
	"recv failure", "send failure", "connection timed out", "operation timed out", "could not resolve host",
	"failed to connect to", "early eof", "connection closed",
	"the requested url returned error: 502", "the requested url returned error: 503",
	"the requested url returned error: 504", "gnutls_handshake",
	"no such host", "connection refused", "i/o timeout", "client.timeout",
}

func isBlocked(err error) bool {
	var sf *stepFailure
	return errors.As(err, &sf) && sf.blocked
}

func IsStepFailure(err error) bool {
	var sf *stepFailure
	return errors.As(err, &sf)
}

type StepError struct {
	StepID   string
	StepType string
	Err      error
}

func (e *StepError) Error() string { return protocol.StepErrorPrefix(e.StepID) + e.Err.Error() }
func (e *StepError) Unwrap() error { return e.Err }

func retryLimit(step config.Step, err error) int {
	if isTransient(err) {
		return max(step.Retries, transientRetries)
	}
	return step.Retries
}

func envf(format string, a ...any) error {
	return &stepFailure{err: fmt.Errorf(format, a...), env: true}
}

func isEnvFailure(err error) bool {
	var sf *stepFailure
	return errors.As(err, &sf) && sf.env
}

type loopLimitError struct {
	step          string
	visits, limit int
}

func (e *loopLimitError) Error() string {
	return fmt.Sprintf("loop limit: step %s ran %d times (max_visits=%d)", e.step, e.visits, e.limit)
}

func isLoopLimit(err error) bool {
	var ll *loopLimitError
	return errors.As(err, &ll)
}
