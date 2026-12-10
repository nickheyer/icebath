package ladder

import (
	"context"
	"math/rand/v2"
	"time"
)

// Failure classifies a model request error for retry-ladder decisions.
type Failure int

const (
	// Never indicates a non-retryable error (auth, policy, malformed request, quota).
	Never Failure = iota
	// Overloaded indicates provider capacity overload.
	Overloaded
	// Outage indicates a provider server error.
	Outage
	// Limited indicates rate limiting.
	Limited
	// Unreached indicates a network or timeout failure.
	Unreached
)

// Stop explains why the retry ladder declined to wait.
type Stop int

const (
	// Going indicates another retry wait should occur.
	Going Stop = iota
	// Refused indicates a non-retryable failure.
	Refused
	// Spent indicates all retry attempts were exhausted.
	Spent
	// Late indicates the provider reset exceeds the remaining total wait budget.
	Late
	// Long indicates the total wait budget is exhausted.
	Long
	// Due indicates the deadline would expire before the wait finishes.
	Due
)

const (
	// Exponential backoff parameters: 15s initial, 60s max, up to 20% jitter, 5s minimum remaining wait.
	first   = 15 * time.Second
	longest = time.Minute
	jitter  = 0.2
	least   = 5 * time.Second
)

// Bounds configures retry limits and time budgets for a Ladder.
type Bounds struct {
	// Tries is the maximum number of waits (0 disables waiting).
	Tries int
	// Total is the maximum cumulative wait duration (0 means unbounded).
	Total time.Duration
	// Until is an optional wall-clock deadline by which any wait must finish.
	Until time.Time
}

// Ladder computes bounded exponential backoff delays across provider recovery cycles.
type Ladder struct {
	bounds Bounds
	tries  int
	waited time.Duration
}

func New(bounds Bounds) *Ladder {
	return &Ladder{bounds: bounds}
}

// Tries returns the number of waits taken so far.
func (l *Ladder) Tries() int {
	return l.tries
}

// Waited returns the cumulative wait duration so far.
func (l *Ladder) Waited() time.Duration {
	return l.waited
}

// Most returns the configured maximum number of tries.
func (l *Ladder) Most() int {
	return l.bounds.Tries
}

// Next computes and records the next retry delay for failure, honoring any provider reset duration.
// Exponential waits run 15s, 30s, 60s... with up to 20% jitter, clamped to remaining budget/deadline (min 5s).
func (l *Ladder) Next(failure Failure, reset time.Duration, now time.Time) (time.Duration, Stop) {
	switch {
	case failure == Never:
		return 0, Refused
	case l.tries >= l.bounds.Tries:
		return 0, Spent
	}
	left := time.Duration(-1)
	if l.bounds.Total > 0 {
		left = l.bounds.Total - l.waited
	}
	room := time.Duration(-1)
	if !l.bounds.Until.IsZero() {
		room = l.bounds.Until.Sub(now)
	}
	var wait time.Duration
	if reset > 0 {
		switch wait = max(reset, time.Second); {
		case left >= 0 && wait > left:
			return 0, Late
		case room >= 0 && wait > room:
			return 0, Due
		}
	} else {
		wait = min(first<<min(l.tries, 8), longest)
		wait += time.Duration(rand.Float64() * jitter * float64(wait))
		if left >= 0 {
			if left < least {
				return 0, Long
			}
			wait = min(wait, left)
		}
		if room >= 0 {
			if room < least {
				return 0, Due
			}
			wait = min(wait, room)
		}
	}
	l.tries++
	l.waited += wait
	return wait, Going
}

// Wait sleeps for length, invoking each at start and once per second until completed, canceled, or each returns false.
func Wait(ctx context.Context, length time.Duration, each func(left time.Duration) bool) (bool, error) {
	end := time.Now().Add(length)
	done := time.NewTimer(length)
	defer done.Stop()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	if !each(length) {
		return false, nil
	}
	for {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-done.C:
			return true, nil
		case <-tick.C:
			left := time.Until(end)
			if left <= 0 {
				return true, nil
			}
			if !each(left) {
				return false, nil
			}
		}
	}
}
