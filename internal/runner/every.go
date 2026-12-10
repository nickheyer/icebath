package runner

import (
	"context"
	"time"
)

// Every runs work on the caller's goroutine at the interval returned by period (clamped to at least 1s) until ctx is canceled or work
// returns an error.
func Every(ctx context.Context, period func() time.Duration, work func(ctx context.Context) error) error {
	for {
		timer := time.NewTimer(max(period(), time.Second))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		if err := work(ctx); err != nil && ctx.Err() == nil {
			return err
		}
	}
}
