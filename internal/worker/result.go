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
