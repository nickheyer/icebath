package provider

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/clock"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// One window of a provider's rate limits, such as its requests or its input tokens
type Bucket struct {
	// What the window counts, as a user reads it
	Name      string
	Limit     int
	Remaining int
	// Seconds until the window resets, as the provider said when it answered; 0 when it said nothing of it
	Reset    float64
	Captured time.Time
	// The window is told only as a share used, as a percent of 100, with no count of requests or tokens
	Share bool
}

// What the window has used, never below zero
func (b Bucket) Used() int {
	return max(b.Limit-b.Remaining, 0)
}

// Share of the window used, in percent, 0 without a limit
func (b Bucket) Percent() float64 {
	if b.Limit <= 0 {
		return 0
	}
	return float64(b.Used()) / float64(b.Limit) * 100
}

// Seconds left until the window resets, counted from when it was captured
func (b Bucket) Left(now time.Time) float64 {
	return max(b.Reset-now.Sub(b.Captured).Seconds(), 0)
}

// Rate limits a provider's answer stated in its headers, whichever vendor's they are
type RateLimits struct {
	// Windows the answer stated, in the order they are shown
	Buckets  []Bucket
	Captured time.Time
	// Provider that answered, by its name in the profile
	Provider string
}

// Windows of rate limits vendors state in the headers of their answers, each by what it counts and the names of its limit, remaining and
// reset headers, as each vendor's documentation names them (fetched Dec 1, 2026):
//   - OpenAI, and Azure OpenAI the same way: x-ratelimit-limit-requests, x-ratelimit-reset-tokens "6m0s", x-ratelimit-limit-project-tokens
//     (developers.openai.com/api/docs/guides/rate-limits). Azure's resets are counts of seconds, "10" and "300"
//     (learn.microsoft.com/azure/foundry/openai/how-to/quota). The hour windows of OpenAI compatible servers beside them
//   - Anthropic: anthropic-ratelimit-requests, -tokens, -input-tokens and -output-tokens, the Priority Tier's anthropic-priority-input-tokens
//     and -output-tokens, each reset "provided in RFC 3339 format" (platform.claude.com/docs/en/api/rate-limits), and fast mode's
//     anthropic-fast-input-tokens and -output-tokens (platform.claude.com/docs/en/build-with-claude/fast-mode)
//   - OpenRouter: X-RateLimit-Limit, -Remaining and -Reset on the error of a limit hit, the reset "in milliseconds since the Unix epoch"
//     (openrouter.ai/docs/api-reference/limits)
//
// xAI, Fireworks and Gemini document no such headers
var windows = []struct{ name, limit, remaining, reset string }{
	{"Requests", "x-ratelimit-limit-requests", "x-ratelimit-remaining-requests", "x-ratelimit-reset-requests"},
	{"Requests an hour", "x-ratelimit-limit-requests-1h", "x-ratelimit-remaining-requests-1h", "x-ratelimit-reset-requests-1h"},
	{"Tokens", "x-ratelimit-limit-tokens", "x-ratelimit-remaining-tokens", "x-ratelimit-reset-tokens"},
	{"Tokens an hour", "x-ratelimit-limit-tokens-1h", "x-ratelimit-remaining-tokens-1h", "x-ratelimit-reset-tokens-1h"},
	{"Project tokens", "x-ratelimit-limit-project-tokens", "x-ratelimit-remaining-project-tokens", "x-ratelimit-reset-project-tokens"},
	{"Requests", "anthropic-ratelimit-requests-limit", "anthropic-ratelimit-requests-remaining", "anthropic-ratelimit-requests-reset"},
	{"Tokens", "anthropic-ratelimit-tokens-limit", "anthropic-ratelimit-tokens-remaining", "anthropic-ratelimit-tokens-reset"},
	{"Input tokens", "anthropic-ratelimit-input-tokens-limit", "anthropic-ratelimit-input-tokens-remaining",
		"anthropic-ratelimit-input-tokens-reset"},
	{"Output tokens", "anthropic-ratelimit-output-tokens-limit", "anthropic-ratelimit-output-tokens-remaining",
		"anthropic-ratelimit-output-tokens-reset"},
	{"Priority input tokens", "anthropic-priority-input-tokens-limit", "anthropic-priority-input-tokens-remaining",
		"anthropic-priority-input-tokens-reset"},
	{"Priority output tokens", "anthropic-priority-output-tokens-limit", "anthropic-priority-output-tokens-remaining",
		"anthropic-priority-output-tokens-reset"},
	{"Fast input tokens", "anthropic-fast-input-tokens-limit", "anthropic-fast-input-tokens-remaining", "anthropic-fast-input-tokens-reset"},
	{"Fast output tokens", "anthropic-fast-output-tokens-limit", "anthropic-fast-output-tokens-remaining", "anthropic-fast-output-tokens-reset"},
	{"Requests", "x-ratelimit-limit", "x-ratelimit-remaining", "x-ratelimit-reset"},
}

// Headers that ask for a wait before the next try: retry-after-ms in milliseconds, as Azure OpenAI sends it on a refusal, and Retry-After in
// seconds or as a date
const (
	retryAfterMS = "retry-after-ms"
	retryAfter   = "Retry-After"
)

// Time until the reset a vendor wrote, in any of the forms vendors write it: an RFC 3339 time (Anthropic), a duration such as 6m0s or 20ms
// (OpenAI), milliseconds or seconds since the epoch (OpenRouter's milliseconds), a count of seconds (Azure), or an HTTP date. Never below
// zero. False for an empty value or one of no such form
func ResetIn(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if n, err := strconv.ParseFloat(value, 64); err == nil && !math.IsNaN(n) && !math.IsInf(n, 0) {
		// A count past a billion seconds, some thirty years, is a moment rather than a wait: milliseconds since the epoch past a trillion
		if n >= 1e9 {
			at, ok := epoch(n, n >= 1e12)
			if !ok {
				return 0, false
			}
			return max(at.Sub(now), 0), true
		}
		return time.Duration(max(n, 0) * float64(time.Second)), true
	}
	if at, ok := clock.ISO(value, time.Local); ok {
		return max(at.Sub(now), 0), true
	}
	if wait, err := time.ParseDuration(strings.ToLower(value)); err == nil {
		return max(wait, 0), true
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(at.Sub(now), 0), true
	}
	return 0, false
}

// Wait an answer asks for before the next try, as its vendor writes it: retry-after-ms, then Retry-After, then the X-RateLimit-Reset
// OpenRouter puts on the error of a limit hit. false when it asks for none. The windows an answer states every time are not read here, as
// they say nothing of whether waiting helps: Anthropic's refusal at the spend cap states them and lifts only next month
func Wait(header http.Header, now time.Time) (time.Duration, bool) {
	if ms, err := strconv.ParseFloat(strings.TrimSpace(header.Get(retryAfterMS)), 64); err == nil && ms >= 0 && ms*float64(time.Millisecond) < math.MaxInt64 {
		return time.Duration(ms * float64(time.Millisecond)), true
	}
	if wait, ok := httpx.RetryAfter(header.Get(retryAfter)); ok {
		return wait, true
	}
	return ResetIn(header.Get("x-ratelimit-reset"), now)
}

// Refill returns the wait until the answer's rate limit windows let a request through again: the latest reset among the spent windows,
// otherwise the earliest reset among all the stated windows. A window whose reset is not ahead counts for neither, so the next window
// stated decides. It returns false when the answer does not state a reset ahead for any window.
func Refill(header http.Header, now time.Time) (time.Duration, bool) {
	var spent, earliest time.Duration
	anySpent, anyReset := false, false
	for _, window := range windows {
		wait, ok := ResetIn(header.Get(window.reset), now)
		if !ok || wait <= 0 {
			continue
		}
		if remaining := strings.TrimSpace(header.Get(window.remaining)); remaining != "" {
			if n, err := strconv.ParseFloat(remaining, 64); err == nil && n <= 0 {
				spent, anySpent = max(spent, wait), true
			}
		}
		if !anyReset || wait < earliest {
			earliest, anyReset = wait, true
		}
	}
	if anySpent {
		return spent, true
	}
	return earliest, anyReset
}

// Wait before the next try of a refused request, as its headers say: the wait it asks for, otherwise the refill of the windows it states; 0
// when they say nothing
func RetryWait(header http.Header, now time.Time) time.Duration {
	if wait, ok := Wait(header, now); ok {
		return wait
	}
	wait, _ := Refill(header, now)
	return wait
}

// Anthropic's account-wide window state: the status header and the resets of the 5-hour and 7-day windows, each an instant
const (
	unifiedStatus = "anthropic-ratelimit-unified-status"
	unified5h     = "anthropic-ratelimit-unified-5h-reset"
	unified7d     = "anthropic-ratelimit-unified-7d-reset"
)

// Unified is Anthropic's account-wide window state an answer states in its anthropic-ratelimit-unified headers
type Unified struct {
	// Open reports the status allowed: the account's windows let requests through, so a refusal is a passing throttle
	Open bool
	// Blocked reports the status blocked or rejected. Reset is the wait until the earliest 5h or 7d reset still ahead, 0 when none is
	Blocked bool
	Reset   time.Duration
}

// UnifiedOf reads the account-wide window state of an answer's headers. The resets are read only for a blocked account, as the resets of
// open windows bind nothing, and only as instants, never as waits
func UnifiedOf(header http.Header, now time.Time) Unified {
	var state Unified
	switch strings.ToLower(strings.TrimSpace(header.Get(unifiedStatus))) {
	case "allowed":
		state.Open = true
	case "blocked", "rejected":
		state.Blocked = true
		for _, name := range []string{unified5h, unified7d} {
			at, ok := Instant(header.Get(name))
			if wait := at.Sub(now); ok && wait > 0 && (state.Reset == 0 || wait < state.Reset) {
				state.Reset = wait
			}
		}
	}
	return state
}

// Instant reads a moment a vendor writes: epoch seconds, epoch milliseconds past 1e12 or an ISO 8601 time, never a wait. A number comes
// first, so digits alone are never read as a date, and a number at or below zero is no moment. An ISO time that names no zone is local
// time
func Instant(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, false
	}
	if n, err := strconv.ParseFloat(value, 64); err == nil {
		return epochOf(n)
	}
	return clock.ISO(value, time.Local)
}

// Moment of a number a vendor writes as an instant: epoch milliseconds past 1e12, otherwise epoch seconds. false for a number at or below
// zero
func epochOf(n float64) (time.Time, bool) {
	if !(n > 0) {
		return time.Time{}, false
	}
	return epoch(n, n > 1e12)
}

// Bounds of the epoch seconds of a moment, the first and the last second of the years 1 to 9999
const (
	firstSecond = -62135596800
	lastSecond  = 253402300799
)

// Moment a count since the Unix epoch names, in milliseconds when ms and otherwise in seconds, in UTC. false for a count that is no number
// or names a moment outside the years 1 to 9999
func epoch(n float64, ms bool) (time.Time, bool) {
	seconds := n
	if ms {
		seconds = n / 1000
	}
	if math.IsNaN(n) || math.IsInf(n, 0) || seconds < firstSecond || seconds >= lastSecond+1 {
		return time.Time{}, false
	}
	whole, part := math.Modf(n)
	if ms {
		return time.UnixMilli(int64(whole)).Add(time.Duration(math.Round(part * float64(time.Millisecond)))).UTC(), true
	}
	return time.Unix(int64(whole), int64(math.Round(part*float64(time.Second)))).UTC(), true
}

// MetadataReset reads the x-ratelimit-reset an aggregator copied into error.metadata.headers of a body, any case: the wait until that
// instant, 0 when it passed. A body that is the error object itself is read the same way. false when the body holds no such header or
// its value is no instant
func MetadataReset(body map[string]any, now time.Time) (time.Duration, bool) {
	payload := body
	if inner, ok := body["error"].(map[string]any); ok {
		payload = inner
	}
	metadata, _ := payload["metadata"].(map[string]any)
	headers, _ := metadata["headers"].(map[string]any)
	// The first name that matches decides, in a fixed order where two differ only in case
	for _, name := range slices.Sorted(maps.Keys(headers)) {
		if strings.ToLower(name) != "x-ratelimit-reset" {
			continue
		}
		at, ok := instantValue(headers[name])
		if !ok {
			return 0, false
		}
		return max(at.Sub(now), 0), true
	}
	return 0, false
}

// Moment a JSON value names as an instant: a number as epoch seconds or milliseconds, a text as Instant reads it
func instantValue(value any) (time.Time, bool) {
	switch v := value.(type) {
	case string:
		return Instant(v)
	case json.Number:
		return Instant(v.String())
	case float64:
		return epochOf(v)
	case float32:
		return epochOf(float64(v))
	case int:
		return epochOf(float64(v))
	case int64:
		return epochOf(float64(v))
	}
	return time.Time{}, false
}

// Whether a header of a provider's answer is one vendors state their rate limits or a wait in, which a client of the answer may read
func LimitHeader(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == retryAfterMS || name == strings.ToLower(retryAfter) || strings.HasPrefix(name, "x-ratelimit-") ||
		strings.HasPrefix(name, "anthropic-ratelimit-") {
		return true
	}
	for _, window := range windows {
		if name == window.limit || name == window.remaining || name == window.reset {
			return true
		}
	}
	return false
}

// Rate limits of an answer's headers, every vendor's windows read the one way, nil when it states none
func ParseRateLimits(header http.Header, provider string, now time.Time) *RateLimits {
	limits := &RateLimits{Captured: now, Provider: provider}
	for _, window := range windows {
		limit, remaining := header.Get(window.limit), header.Get(window.remaining)
		if strings.TrimSpace(limit) == "" && strings.TrimSpace(remaining) == "" {
			continue
		}
		bucket := Bucket{Name: window.name, Limit: count(limit), Remaining: count(remaining), Captured: now}
		if wait, ok := ResetIn(header.Get(window.reset), now); ok {
			bucket.Reset = wait.Seconds()
		}
		limits.Buckets = append(limits.Buckets, bucket)
	}
	if len(limits.Buckets) == 0 {
		return nil
	}
	return limits
}

// Whole number a header writes, 0 for none
func count(value string) int {
	n, _ := strconv.ParseFloat(strings.TrimSpace(value), 64)
	return int(n)
}

// Lines of the windows that have a limit under a title saying whose they are and how old: how much each has used and when it resets,
// then a warning for each nearly spent. None before any answer stated limits
func (l *RateLimits) Lines(now time.Time) []string {
	if l == nil || l.Captured.IsZero() {
		return nil
	}
	var rows, warnings []string
	for _, b := range l.Buckets {
		if b.Limit <= 0 {
			continue
		}
		// A window whose reset passed since the answer was read is spent no more. A window whose reset the provider did not state says
		// nothing of it
		left := b.Left(now)
		resets := ""
		switch {
		case left > 0:
			resets = "resets in " + strs.About(time.Duration(left*float64(time.Second)))
		case b.Reset > 0:
			resets = "has reset since"
		}
		row := fmt.Sprintf("%s: %.0f%% used, %s of %s, %s left", b.Name, b.Percent(), strs.Thousands(b.Used()), strs.Thousands(b.Limit),
			strs.Thousands(b.Remaining))
		if b.Share {
			row = fmt.Sprintf("%s: %.0f%% used", b.Name, b.Percent())
		}
		if resets != "" {
			row += ", " + resets
		}
		rows = append(rows, row)
		switch {
		case b.Percent() < 80:
		case left > 0:
			warnings = append(warnings, fmt.Sprintf("⚠ %s is %.0f%% used and %s.", b.Name, b.Percent(), resets))
		case b.Reset <= 0:
			warnings = append(warnings, fmt.Sprintf("⚠ %s is %.0f%% used.", b.Name, b.Percent()))
		}
	}
	if len(rows) == 0 {
		return nil
	}
	freshness := "just now"
	if age := now.Sub(l.Captured); age >= 5*time.Second {
		freshness = strs.About(age) + " ago"
	}
	name := cmp.Or(l.Provider, "the provider")
	return append(append([]string{fmt.Sprintf("**Rate limits for %s**, read %s", name, freshness)}, rows...), warnings...)
}
