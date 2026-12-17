package worker

import (
	"context"
	"log/slog"
	"time"

	"github.com/joaovescudero/drover/internal/client"
)

const (
	resultAttempts       = 5
	finalizeAttempts     = 10
	resultTimeout        = 30 * time.Second
	defaultResultBackoff = 2 * time.Second
)

func (w *Worker) postResult(ctx context.Context, path string, body any) error {
	return deliver(ctx, w.api, w.log, path, body, resultAttempts, w.cfg.ResultBackoff)
}

func deliver(ctx context.Context, api *client.Client, log *slog.Logger, path string, body any, attempts int, unit time.Duration) error {
	var err error
	for i := range attempts {
		rctx, cancel := context.WithTimeout(context.Background(), resultTimeout)
		_, err = api.Do(rctx, "POST", path, body, nil)
		cancel()
		if !client.IsTemporary(err) || i == attempts-1 {
			return err
		}
		log.Warn("result post failed; retrying", "path", path, "attempt", i+1, "err", err)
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
