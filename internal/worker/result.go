package worker

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/joaovescudero/drover/internal/client"
)

const (
	// resultAttempts is how many times postResult tries to deliver a result.
	resultAttempts = 5
	// resultTimeout bounds each attempt.
	resultTimeout = 30 * time.Second
	// defaultResultBackoff is the backoff unit: attempt i+1 waits (i+1)*unit.
	defaultResultBackoff = 2 * time.Second
)

// postResult POSTs the outcome of a job (close, ingest, autopilot cycle),
// retrying temporary failures (network errors, 5xx, 429) with a linear
// backoff. Success and any other 4xx return at once. Each attempt has its own
// timeout on a context not derived from ctx, so a stopping worker can still
// report; ctx only stops the waits between attempts (the first attempt always
// runs). Callers keep the job in their active set (heartbeat) until this
// returns, so its lease keeps being renewed while retrying.
//
// A 409 on a retry may mean an earlier attempt was stored by the server but
// its response was lost: nothing is repeated, so callers treat 409 as
// "claim lost" either way.
func (w *Worker) postResult(ctx context.Context, path string, body any) error {
	unit := defaultResultBackoff
	if w.cfg != nil && w.cfg.ResultBackoff > 0 {
		unit = w.cfg.ResultBackoff
	}
	var err error
	for i := 0; i < resultAttempts; i++ {
		rctx, cancel := context.WithTimeout(context.Background(), resultTimeout)
		_, err = w.api.Do(rctx, "POST", path, body, nil)
		cancel()
		if err == nil || !temporaryResultErr(err) || i == resultAttempts-1 {
			return err
		}
		w.log.Warn("result post failed; retrying", "path", path, "attempt", i+1, "err", err)
		t := time.NewTimer(time.Duration(i+1) * unit)
		select {
		case <-ctx.Done():
			t.Stop()
			return err
		case <-t.C:
		}
	}
	return err
}

// temporaryResultErr reports whether a failed result POST is worth retrying:
// transport errors (the request may never have reached the server), 5xx and
// 429. Other statuses are the server's final answer.
func temporaryResultErr(err error) bool {
	var se *client.StatusError
	if errors.As(err, &se) {
		return se.Code >= 500 || se.Code == http.StatusTooManyRequests
	}
	return true
}

// isConflict reports whether err is a 409 from the control plane.
func isConflict(err error) bool {
	var se *client.StatusError
	return errors.As(err, &se) && se.Code == http.StatusConflict
}
