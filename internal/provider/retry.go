package provider

import (
	"fmt"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How a request that failed is tried again: the wait before the next try, the retries it may take in all, why it waits as the user reads
// it, and the name of the schedule for the log
type Retry struct {
	Wait    time.Duration
	Retries int
	Reason  string
	Policy  string
	// The schedule is the kind's own, rather than the caller's
	Own bool
}

// Name of the caller's own schedule in the log
const DefaultPolicy = "default"

// Retry n, counted from 1, of a request on the route that the kind refused with the failure, given what is known of the route's model and
// the caller's own wait and retries: the kind's schedule when its Backoff claims the failure and the provider named no wait of its own,
// never with fewer retries than the caller's, otherwise the caller's
func (s Spec) Retry(route Route, facts Facts, failure *APIError, attempt int, wait time.Duration, retries int) Retry {
	retry := Retry{Wait: wait, Retries: retries, Reason: failure.waiting(wait), Policy: DefaultPolicy}
	if s.Backoff == nil || failure.RetryAfter > 0 {
		return retry
	}
	own, ok := s.Backoff(route, facts, failure, attempt, wait)
	if !ok {
		return retry
	}
	own.Retries, own.Own = max(own.Retries, retries), true
	if own.Reason == "" {
		own.Reason = retry.Reason
	}
	if own.Policy == "" {
		own.Policy = retry.Policy
	}
	return own
}

// Line shown while retry n waits, such as "The provider is limiting requests. Trying again in 4 seconds, retry 2 of 3."
func (r Retry) Line(attempt int) string {
	return fmt.Sprintf("%s Trying again in %s, retry %d of %d.", r.Reason, strs.About(r.Wait), attempt, r.Retries)
}

// Why a request that failed waits before it is tried again: the limit the provider set and when it lifts, when that is past the wait,
// otherwise that it failed
func (e *APIError) waiting(wait time.Duration) string {
	if e.Kind != ErrRateLimit {
		return "The request to the provider failed."
	}
	if e.RetryAfter > wait {
		return "The provider is limiting requests. Its limit lifts in " + strs.Span(e.RetryAfter.Truncate(time.Minute)+time.Minute) + "."
	}
	return "The provider is limiting requests."
}
