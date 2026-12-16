package worker

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/client"
)

func statusErr(code int) error {
	return &client.StatusError{Method: "POST", Path: "/x", Code: code}
}

func TestRetryResult(t *testing.T) {
	transport := errors.New("connection reset")
	for _, tc := range []struct {
		name  string
		errs  []error
		want  error
		calls int
	}{
		{"first try", []error{nil}, nil, 1},
		{"nth try", []error{statusErr(503), transport, statusErr(429), nil}, nil, 4},
		{"5xx gives up", []error{statusErr(500), statusErr(502), statusErr(503), statusErr(504)}, statusErr(504), 4},
		{"429 gives up", []error{statusErr(429), statusErr(429), statusErr(429), statusErr(429)}, statusErr(429), 4},
		{"transport gives up", []error{transport, transport, transport, transport}, transport, 4},
		{"409", []error{statusErr(409), nil}, statusErr(409), 1},
		{"400", []error{statusErr(400), nil}, statusErr(400), 1},
		{"401", []error{statusErr(401), nil}, statusErr(401), 1},
		{"404", []error{statusErr(404), nil}, statusErr(404), 1},
		{"4xx after retry", []error{statusErr(503), statusErr(404), nil}, statusErr(404), 2},
	} {
		calls := 0
		var retries []int
		err := retryResult(context.Background(), 4, time.Millisecond, func() error {
			e := tc.errs[calls]
			calls++
			return e
		}, func(n int, err error) {
			if err == nil {
				t.Errorf("%s: onRetry with nil err", tc.name)
			}
			retries = append(retries, n)
		})
		if calls != tc.calls {
			t.Errorf("%s: calls = %d, want %d", tc.name, calls, tc.calls)
		}
		if tc.want == nil && err != nil || tc.want != nil && (err == nil || err.Error() != tc.want.Error()) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
		var want []int
		for i := 1; i < calls; i++ {
			want = append(want, i)
		}
		if !slices.Equal(retries, want) {
			t.Errorf("%s: retries = %v, want %v", tc.name, retries, want)
		}
	}
}

func TestRetryResultCancelledCtx(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	err := retryResult(ctx, 5, time.Millisecond, func() error {
		calls++
		return statusErr(503)
	}, func(int, error) {})
	if calls != 1 || err == nil || !temporaryResultErr(err) || errors.Is(err, context.Canceled) {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestRetryResultCancelledMidWait(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	start := time.Now()
	err := retryResult(ctx, 5, time.Hour, func() error {
		calls++
		return statusErr(502)
	}, func(int, error) {
		go func() {
			time.Sleep(5 * time.Millisecond)
			cancel()
		}()
	})
	if calls != 1 || err == nil || err.Error() != statusErr(502).Error() {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v after cancel", d)
	}
}

func TestResultBackoff(t *testing.T) {
	for _, tc := range []struct{ in, want time.Duration }{
		{0, defaultResultBackoff},
		{-time.Second, defaultResultBackoff},
		{time.Millisecond, time.Millisecond},
	} {
		if got := resultBackoff(tc.in); got != tc.want {
			t.Errorf("resultBackoff(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
