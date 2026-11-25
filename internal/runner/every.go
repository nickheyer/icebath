package runner

import (
	"context"
	"time"
)

// Does the work every period until the context ends, in the goroutine that calls it, as a Starter does work of its own: the period is read
// again before each wait so a change of a setting takes hold, never less than a second, and one run of the work goes at a time, the next
// wait starting once it returned. nil once the context ended; an error of the work ends it with that error, which has the Starter that
// returns it started again after a wait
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
