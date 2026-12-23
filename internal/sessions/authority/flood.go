package authority

import (
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Delivery obligations track outbound chat replies across crashes, reconnects, and rate limits.
// This file defines the vocabulary and flood-control parsing shared with the host's Deliveries repository.

// Delivery obligation limits.
const (
	// ObligationMaxAttempts caps send attempts before a sweep marks an obligation abandoned.
	ObligationMaxAttempts = 3
	// ObligationStaleAfter is the age after which a pending or failed obligation is abandoned.
	ObligationStaleAfter = 24 * time.Hour
	// ObligationRetention is the retention period for delivered or abandoned obligations after their last update.
	ObligationRetention = 7 * 24 * time.Hour
	// ObligationMaxRows caps retained obligations, pruning oldest delivered rows first, then abandoned, then remaining rows.
	ObligationMaxRows = 500
)

// ObligationState is the stored status of a delivery obligation.
type ObligationState string

const (
	// ObligationPending is queued for initial delivery.
	ObligationPending ObligationState = "pending"
	// ObligationAttempting is currently being sent (or left mid-send after a crash).
	ObligationAttempting ObligationState = "attempting"
	// ObligationDelivered was accepted by the chat platform.
	ObligationDelivered ObligationState = "delivered"
	// ObligationFailed failed on its last send attempt, recording LastError.
	ObligationFailed ObligationState = "failed"
	// ObligationAbandoned exhausted retries or aged out and will not be retried.
	ObligationAbandoned ObligationState = "abandoned"
)

// ObligationStates returns all obligation states in schema order.
func ObligationStates() []ObligationState {
	return []ObligationState{ObligationPending, ObligationAttempting, ObligationDelivered, ObligationFailed, ObligationAbandoned}
}

// Valid reports whether s is in ObligationStates.
func (s ObligationState) Valid() bool { return slices.Contains(ObligationStates(), s) }

// Owed reports whether s represents an undelivered obligation (pending, attempting, or failed).
func (s ObligationState) Owed() bool {
	return s == ObligationPending || s == ObligationAttempting || s == ObligationFailed
}

// ObligationErrorMax limits stored error length in characters.
const ObligationErrorMax = 500

// ObligationError normalizes failure to valid UTF-8 truncated to ObligationErrorMax runes.
func ObligationError(failure string) string {
	return coordChars(StoredText(failure), ObligationErrorMax)
}

// ObligationDefaultProfile is the fallback profile name when an obligation has no platform connection profile.
const ObligationDefaultProfile = "default"

// ObligationProfile trims whitespace and returns ObligationDefaultProfile if empty.
func ObligationProfile(profile string) string {
	if profile = jsonx.PyStrip(profile); profile == "" {
		return ObligationDefaultProfile
	}
	return profile
}

// Recovery prefixes prepended to re-sent replies that may partially duplicate earlier messages.
const (
	// ObligationRestartMarker prefixes replies retried after icebath restarted mid-send.
	ObligationRestartMarker = "Recovered reply: icebath restarted while sending this reply, so it may arrive twice.\n\n"
	// ObligationReconnectedMarker prefixes replies retried after the chat platform reconnected following a failure.
	ObligationReconnectedMarker = "Recovered reply: the chat platform reconnected after this reply failed to send, so it may arrive twice.\n\n"
	// ObligationFloodMarker prefixes replies retried after a platform rate limit rejected part of a message.
	ObligationFloodMarker = "Recovered reply: the chat platform rate-limited this reply, so part of it may already have been sent.\n\n"
)

// Obligation represents an outbound chat reply recorded prior to sending.
type Obligation struct {
	ID         string
	SessionKey string
	Platform   string
	Chat       string
	Thread     string
	Content    string
	Profile    string
}

// ClaimedObligation represents an obligation claimed for retry or adopted during a flood-control backoff window.
type ClaimedObligation struct {
	Obligation
	// Attempts is the updated send count after claiming (unchanged when Adopted is true).
	Attempts int
	// NeedsMarker reports whether the resend requires a recovery prefix because a prior send may have succeeded.
	NeedsMarker bool
	// Marker is the recovery prefix for the claim, or empty if none or ObligationRestartMarker applies.
	Marker string
	// Runtime reports a live reconnect claim by this process rather than a boot sweep claim.
	Runtime bool
	// LastError is the error recorded before this claim.
	LastError string
	// Adopted indicates flood-control adoption without consuming a claim, waiting until NotBefore.
	Adopted   bool
	NotBefore time.Time
}

// FailedObligation summarizes a failed obligation for retry scheduling.
type FailedObligation struct {
	Platform  string
	Profile   string
	Updated   time.Time
	LastError string
	Attempts  int
	Created   time.Time
}

// RetryCandidate is a failed obligation for a platform/profile evaluated by the runtime retry sweep.
type RetryCandidate struct {
	ID        string
	Updated   time.Time
	LastError string
	Attempts  int
}

// RetryDue pairs a RetryCandidate with its earliest eligible retry timestamp for compare-and-swap claiming.
type RetryDue struct {
	RetryCandidate
	NotBefore time.Time
}

// FloodWaitDefault is the fallback backoff duration when a rate-limit error provides no valid delay.
const FloodWaitDefault = time.Minute

// floodPrefix prefixes normalized rate-limit error strings ("flood_control:<seconds>").
const floodPrefix = "flood_control:"

// floodRaw matches platform rate-limit error messages containing a retry delay in seconds.
var floodRaw = lazyRegexp(`(?i)flood control exceeded.*?retry in[\t\n\v\f\r\x1c-\x1f\x85\p{Z}]+(\p{Nd}+(?:\.\p{Nd}+)?)`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// FloodFailure formats a rate-limit error string for wait ("flood_control:<seconds>").
func FloodFailure(wait time.Duration) string {
	return floodPrefix + strconv.FormatFloat(wait.Seconds(), 'f', -1, 64)
}

// IsFlood reports whether failure indicates a platform rate limit.
func IsFlood(failure string) bool {
	text := strings.ToLower(jsonx.PyStrip(failure))
	if strings.HasPrefix(text, floodPrefix) {
		return true
	}
	_, found := floodSeconds(text)
	return found
}

// FloodWait parses the requested retry backoff from failure, returning FloodWaitDefault if missing or non-positive.
func FloodWait(failure string) time.Duration {
	text := strings.ToLower(jsonx.PyStrip(failure))
	wait := FloodWaitDefault.Seconds()
	if rest, ok := strings.CutPrefix(text, floodPrefix); ok {
		if seconds, err := jsonx.PyFloat(jsonx.PyStrip(rest)); err == nil {
			wait = seconds
		}
	} else if seconds, found := floodSeconds(text); found {
		wait = seconds
	}
	switch {
	case !(wait > 0):
		return FloodWaitDefault
	case wait >= float64(math.MaxInt64/int64(time.Second)):
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(wait * float64(time.Second))
}

// FloodNotBefore computes the earliest retry timestamp by adding FloodWait(failure) to updated (or Unix epoch if zero).
func FloodNotBefore(updated time.Time, failure string) time.Time {
	if updated.IsZero() {
		updated = time.Unix(0, 0)
	}
	return updated.Add(FloodWait(failure))
}

// floodSeconds extracts the numeric retry delay from a platform rate-limit message.
func floodSeconds(text string) (float64, bool) {
	match := floodRaw().FindStringSubmatch(text)
	if match == nil {
		return 0, false
	}
	seconds, err := jsonx.PyFloat(match[1])
	if err != nil {
		return 0, false
	}
	return seconds, true
}
