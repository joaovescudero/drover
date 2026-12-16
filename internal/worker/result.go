package worker

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/joaovescudero/drover/internal/client"
)

const (
	resultAttempts       = 5
	resultTimeout        = 30 * time.Second
	defaultResultBackoff = 2 * time.Second
)

func (w *Worker) postResult(ctx context.Context, path string, body any) error {
	var unit time.Duration
	if w.cfg != nil {
		unit = w.cfg.ResultBackoff
	}
	return retryResult(ctx, resultAttempts, resultBackoff(unit), func() error {
		rctx, cancel := context.WithTimeout(context.Background(), resultTimeout)
		defer cancel()
		_, err := w.api.Do(rctx, "POST", path, body, nil)
		return err
	}, func(n int, err error) {
		w.log.Warn("result post failed; retrying", "path", path, "attempt", n, "err", err)
	})
}

func resultBackoff(d time.Duration) time.Duration {
	if d <= 0 {
		return defaultResultBackoff
	}
	return d
}

func retryResult(ctx context.Context, attempts int, unit time.Duration, try func() error, onRetry func(attempt int, err error)) error {
	var err error
	for i := 0; i < attempts; i++ {
		err = try()
		if err == nil || !temporaryResultErr(err) || i == attempts-1 {
			return err
		}
		onRetry(i+1, err)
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

func temporaryResultErr(err error) bool {
	var se *client.StatusError
	if errors.As(err, &se) {
		return se.Code >= 500 || se.Code == http.StatusTooManyRequests
	}
	return true
}

func isConflict(err error) bool {
	var se *client.StatusError
	return errors.As(err, &se) && se.Code == http.StatusConflict
}
