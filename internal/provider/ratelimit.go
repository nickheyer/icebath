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

// Bucket describes a single provider rate-limit window (such as requests or input tokens).
type Bucket struct {
	// Name is the display label for the metered resource.
	Name      string
	Limit     int
	Remaining int
	// Reset is the number of seconds until the window resets when captured, or 0 if unknown.
	Reset    float64
	Captured time.Time
	// Share indicates the window reports only percentage used without token/request counts.
	Share bool
}

// Used returns the consumed count, clamped to at least zero.
func (b Bucket) Used() int {
	return max(b.Limit-b.Remaining, 0)
}

// Percent returns the percentage used, or 0 when Limit is non-positive.
func (b Bucket) Percent() float64 {
	if b.Limit <= 0 {
		return 0
	}
	return float64(b.Used()) / float64(b.Limit) * 100
}

// Left returns the remaining seconds until reset relative to now.
func (b Bucket) Left(now time.Time) float64 {
	return max(b.Reset-now.Sub(b.Captured).Seconds(), 0)
}

// RateLimits holds parsed rate-limit buckets from a provider response.
type RateLimits struct {
	// Buckets lists rate-limit windows in display order.
	Buckets  []Bucket
	Captured time.Time
	// Provider is the profile provider key.
	Provider string
}

// windows maps the standard rate-limit response header sets: the x-ratelimit headers of OpenAI-style APIs and the headers of the
// Anthropic Messages format.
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

// Retry wait headers: retry-after-ms (milliseconds) and Retry-After (seconds or HTTP date).
const (
	retryAfterMS = "retry-after-ms"
	retryAfter   = "Retry-After"
)

// ResetIn parses a vendor rate-limit reset value (RFC 3339, Go duration, epoch seconds/ms, seconds float, or HTTP date) relative to now.
func ResetIn(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if n, err := strconv.ParseFloat(value, 64); err == nil && !math.IsNaN(n) && !math.IsInf(n, 0) {
		// Values >= 1e9 (~30 years) represent Unix timestamps (milliseconds when >= 1e12).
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

// Wait returns the explicit retry delay requested by response headers (retry-after-ms, Retry-After, or x-ratelimit-reset), ignoring
// informational window headers and unexhausted x-ratelimit-reset buckets.
func Wait(header http.Header, now time.Time) (time.Duration, bool) {
	if ms, err := strconv.ParseFloat(strings.TrimSpace(header.Get(retryAfterMS)), 64); err == nil && ms >= 0 && ms*float64(time.Millisecond) < math.MaxInt64 {
		return time.Duration(ms * float64(time.Millisecond)), true
	}
	if wait, ok := httpx.RetryAfter(header.Get(retryAfter)); ok {
		return wait, true
	}
	if positiveRemaining(header.Get("x-ratelimit-remaining")) {
		return 0, false
	}
	return ResetIn(header.Get("x-ratelimit-reset"), now)
}

// positiveRemaining reports whether value parses as a finite positive remaining count.
func positiveRemaining(value string) bool {
	n, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	return err == nil && !math.IsNaN(n) && !math.IsInf(n, 0) && n > 0
}

// Refill returns the duration until rate-limit windows reopen: the latest reset among exhausted windows, or the earliest positive reset across
// windows that omit an explicit positive remaining count.
func Refill(header http.Header, now time.Time) (time.Duration, bool) {
	var spent, earliest time.Duration
	anySpent, anyReset := false, false
	for _, window := range windows {
		wait, ok := ResetIn(header.Get(window.reset), now)
		if !ok || wait <= 0 {
			continue
		}
		if remaining := strings.TrimSpace(header.Get(window.remaining)); remaining != "" {
			if n, err := strconv.ParseFloat(remaining, 64); err == nil && !math.IsNaN(n) && !math.IsInf(n, 0) {
				if n <= 0 {
					spent, anySpent = max(spent, wait), true
				}
				continue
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

// RetryWait returns the retry delay from Wait, falling back to Refill or 0.
func RetryWait(header http.Header, now time.Time) time.Duration {
	if wait, ok := Wait(header, now); ok {
		return wait
	}
	wait, _ := Refill(header, now)
	return wait
}

// Unified rate-limit header names of the Anthropic Messages format.
const (
	unifiedStatus = "anthropic-ratelimit-unified-status"
	unified5h     = "anthropic-ratelimit-unified-5h-reset"
	unified7d     = "anthropic-ratelimit-unified-7d-reset"
)

// Unified holds the account-wide unified rate-limit header state of the Anthropic Messages format.
type Unified struct {
	// Open reports status "allowed", indicating a transient throttle rather than an exhausted account.
	Open bool
	// Blocked reports status "blocked" or "rejected"; Reset is the shortest remaining wait among 5h/7d resets.
	Blocked bool
	Reset   time.Duration
}

// UnifiedOf parses the Messages format unified rate-limit headers relative to now. Resets are read only when blocked or rejected.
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

// Instant parses an epoch timestamp (seconds, or milliseconds above 1e12) or ISO 8601 timestamp (defaulting to local time).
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

// epochOf converts a positive Unix timestamp (milliseconds when > 1e12, otherwise seconds) to time.Time.
func epochOf(n float64) (time.Time, bool) {
	if !(n > 0) {
		return time.Time{}, false
	}
	return epoch(n, n > 1e12)
}

// Valid Unix epoch second bounds for years 0001 through 9999.
const (
	firstSecond = -62135596800
	lastSecond  = 253402300799
)

// epoch converts a Unix timestamp in seconds or milliseconds to UTC time.Time within years 1..9999.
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

// MetadataReset extracts an x-ratelimit-reset timestamp from error.metadata.headers in a JSON error body.
func MetadataReset(body map[string]any, now time.Time) (time.Duration, bool) {
	payload := body
	if inner, ok := body["error"].(map[string]any); ok {
		payload = inner
	}
	metadata, _ := payload["metadata"].(map[string]any)
	headers, _ := metadata["headers"].(map[string]any)
	for name, raw := range headers {
		if strings.EqualFold(name, "x-ratelimit-remaining") && positiveRemaining(fmt.Sprint(raw)) {
			return 0, false
		}
	}
	// Iterate in sorted order for determinism if keys differ only by case.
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

// instantValue parses a JSON number or string as a timestamp.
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

// LimitHeader reports whether name is a recognized rate-limit or retry-after HTTP header.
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

// ParseRateLimits parses vendor rate-limit headers into RateLimits, or returns nil if none are present.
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

// count parses an integer header value, returning 0 if invalid.
func count(value string) int {
	n, _ := strconv.ParseFloat(strings.TrimSpace(value), 64)
	return int(n)
}

// Lines formats active rate-limit windows and high-usage warnings for display relative to now.
func (l *RateLimits) Lines(now time.Time) []string {
	if l == nil || l.Captured.IsZero() {
		return nil
	}
	var rows, warnings []string
	for _, b := range l.Buckets {
		if b.Limit <= 0 {
			continue
		}
		// Skip reset warnings for windows with an elapsed reset time.
		left := b.Left(now)
		resets := ""
		switch {
		case left > 0:
			resets = "resets in " + strs.About(time.Duration(left*float64(time.Second)))
		case b.Reset > 0:
			resets = "already reset"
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
	return append(append([]string{fmt.Sprintf("**Rate limits for %s**, checked %s", name, freshness)}, rows...), warnings...)
}
