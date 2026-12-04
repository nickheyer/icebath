package ladder

import (
	"context"
	"math/rand/v2"
	"time"
)

// What made a request to the model fail, as the ladder takes it
type Failure int

const (
	// A failure waiting never mends: a refused key, a refusal of what was asked, a bad request, credit run out
	Never Failure = iota
	// The provider said it is overloaded
	Overloaded
	// The provider failed on its side
	Outage
	// The provider limits the requests it takes
	Limited
	// No answer came: the network failed or the provider did not answer in time
	Unreached
)

// Why the ladder stops rather than waits
type Stop int

const (
	// It waits, and the request is tried again
	Going Stop = iota
	// The failure is one waiting never mends
	Refused
	// Every wait it may take was taken
	Spent
	// The provider takes requests again only later than what is left of the wait in all
	Late
	// The wait in all is spent
	Long
	// The time limit of the work comes before the wait would end
	Due
)

const (
	// First wait, doubled with each one after it up to the longest
	first   = 15 * time.Second
	longest = time.Minute
	// Most a wait is lengthened at random, as a share of it, so the requests of many sessions do not come back at once
	jitter = 0.2
	// Shortest wait worth taking once a bound shortened it
	least = 5 * time.Second
)

// How far the ladder may go
type Bounds struct {
	// Waits it may take, none when zero
	Tries int
	// Longest it waits in all, no bound when zero
	Total time.Duration
	// Moment by which a wait must have ended, such as the time limit of a reply or of a run. None when zero
	Until time.Time
}

// The waits of one request that keeps failing, each taken once every retry and fallback of a try failed
type Ladder struct {
	bounds Bounds
	tries  int
	waited time.Duration
}

func New(bounds Bounds) *Ladder {
	return &Ladder{bounds: bounds}
}

// Waits taken so far
func (l *Ladder) Tries() int {
	return l.tries
}

// Time waited so far, in all
func (l *Ladder) Waited() time.Duration {
	return l.waited
}

// Waits the ladder may take in all
func (l *Ladder) Most() int {
	return l.bounds.Tries
}

// Wait before the next try after the failure, counted as taken, or why the ladder stops. A reset the provider gave is waited whole, and
// stops the ladder when it ends later than the wait in all or the time limit allow. Otherwise the waits go 15 seconds, 30, then a minute
// each, each up to a fifth longer at random, shortened to what is left of the wait in all and of the time limit, and none shorter than 5
// seconds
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

// Waits the length given, telling each what is left of it as the wait starts and once a second after: true once it ran its whole length,
// false when each said to stop, and the context's error when it ended first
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
