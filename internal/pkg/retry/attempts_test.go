package retry

import (
	"context"
	"errors"
	"github.com/stretchr/testify/require"
	"testing"
	"testing/synctest"
	"time"
)

func TestDoWithAttemptsReportsExecutedWork(t *testing.T) {
	failure := errors.New("temporary failure")
	for _, tt := range []struct {
		name                string
		succeedOn, cancelOn int
		retryable           bool
		wantAttempts        int
		wantErr             error
	}{
		{name: "success", succeedOn: 3, retryable: true, wantAttempts: 3},
		{name: "exhausted", retryable: true, wantAttempts: 4, wantErr: failure},
		{name: "not retryable", wantAttempts: 1, wantErr: failure},
		{name: "cancel during backoff", cancelOn: 2, retryable: true, wantAttempts: 2, wantErr: context.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				cfg := Config{MaxAttempts: 4, Initial: time.Second, Multiplier: 2, Max: 2 * time.Second,
					RetryIf: func(error) bool { return tt.retryable },
				}
				var delays []time.Duration
				cfg.OnRetry = func(attempt int, err error, delay time.Duration) {
					require.ErrorIs(t, err, failure)
					delays = append(delays, delay)
					if attempt == tt.cancelOn {
						cancel()
					}
				}
				calls := 0
				attempts, err := DoWithAttempts(ctx, cfg, func() error {
					calls++
					if calls == tt.succeedOn {
						return nil
					}
					return failure
				})
				require.ErrorIs(t, err, tt.wantErr)
				require.Equal(t, tt.wantAttempts, attempts)
				require.Equal(t, calls, attempts)
				if tt.name == "exhausted" {
					require.Equal(t, []time.Duration{time.Second, 2 * time.Second, 2 * time.Second}, delays)
				}
			})
		})
	}
}
