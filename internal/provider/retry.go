package provider

import (
	"fmt"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Retry defines a retry backoff plan for a failed request.
type Retry struct {
	Wait    time.Duration
	Retries int
	Reason  string
	Policy  string
	// Own reports whether the schedule came from the provider spec rather than the caller default.
	Own bool
}

// DefaultPolicy is the fallback retry policy name.
const DefaultPolicy = "default"

// Retry returns the backoff plan for attempt (1-based) on failure, preferring s.Backoff unless RetryAfter is set.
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

// Line formats a status message for retry attempt.
func (r Retry) Line(attempt int) string {
	return fmt.Sprintf("%s Trying again in %s, retry %d of %d.", r.Reason, strs.About(r.Wait), attempt, r.Retries)
}

// waiting returns a user-facing summary of why the retry is delayed.
func (e *APIError) waiting(wait time.Duration) string {
	if e.Kind != ErrRateLimit {
		return "The request to the provider failed."
	}
	if e.RetryAfter > wait {
		return "The provider is rate-limiting requests. Limit resets in " + strs.Span(e.RetryAfter.Truncate(time.Minute)+time.Minute) + "."
	}
	return "The provider is rate-limiting requests."
}
