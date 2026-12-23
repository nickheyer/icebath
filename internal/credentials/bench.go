package credentials

import (
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// Cooldown kinds persisted with an account cooldown entry: explicit reset window, exhausted quota without a reset time, transient backoff, or missing model entitlement.
const (
	CooldownWindow      = "window"
	CooldownQuota       = "quota"
	CooldownTransient   = "transient"
	CooldownEntitlement = "entitlement"
)

// Transient throttle backoff durations and the quiet period after which the strike counter resets.
var transientBackoff = [3]time.Duration{30 * time.Second, 2 * time.Minute, 5 * time.Minute}

const streakReset = 15 * time.Minute

// verdictOf returns the error's classifier reason, or infers one from its HTTP status code or error kind.
func verdictOf(failure *provider.APIError) provider.Reason {
	if failure.Reason != "" {
		return failure.Reason
	}
	switch failure.StatusCode {
	case 402:
		return provider.ReasonBilling
	case 429:
		return provider.ReasonRateLimit
	case 401, 403:
		return provider.ReasonAuth
	}
	switch failure.Kind {
	case provider.ErrAuth:
		return provider.ReasonAuth
	case provider.ErrQuota:
		return provider.ReasonBilling
	case provider.ErrRateLimit:
		return provider.ReasonRateLimit
	}
	return ""
}

// benchKind classifies a failure into a cooldown kind, or returns "" if it is not a limit failure.
func benchKind(code int, failure *provider.APIError, reason provider.Reason, resets time.Time) string {
	switch {
	case failure.WindowOpen:
		return CooldownTransient
	case !resets.IsZero():
		return CooldownWindow
	case reason == provider.ReasonBilling && failure.Unverified:
		// Unverified billing errors from ambiguous bodies get only a short cooldown.
		return ""
	case code == 402 || reason == provider.ReasonBilling:
		return CooldownQuota
	case code != 429 && reason != provider.ReasonRateLimit && reason != provider.ReasonOverloaded:
		return ""
	case failure.Spent || failure.Reason == "" && failure.Kind == provider.ErrQuota:
		return CooldownQuota
	}
	return CooldownTransient
}

// affordable matches credit-limit errors that state the remaining affordable output token count.
var affordable = lazyRegexp(`(?i)can only afford\s+([0-9][0-9,]*)`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Token safety margin and minimum useful output cap when lowering max_tokens.
const (
	affordMargin = 64
	affordFloor  = 512
)

// Affordable parses a credit-limit message and returns a lowered output token cap with margin, or false if below the minimum.
func Affordable(message string) (int, bool) {
	found := affordable().FindStringSubmatch(message)
	if found == nil {
		return 0, false
	}
	covered, err := strconv.Atoi(strings.ReplaceAll(found[1], ",", ""))
	if err != nil || covered-affordMargin < affordFloor {
		return 0, false
	}
	return covered - affordMargin, true
}

// strike increments the transient strike counter, resetting after streakReset of inactivity.
func strike(status Status, now time.Time) int {
	if status.Struck.IsZero() || now.Sub(status.Struck) > streakReset {
		return 1
	}
	return status.Strikes + 1
}

// transientWait returns the backoff duration for the given strike count.
func transientWait(strikes int) time.Duration {
	step := max(strikes, 1)
	return transientBackoff[min(step, len(transientBackoff))-1]
}

// benching determines the cooldown kind, updated strike count, and reset time for a failure.
func benching(prior Status, code int, failure *provider.APIError, reason provider.Reason, resets, now time.Time) (string, int, time.Time) {
	kind := benchKind(code, failure, reason, resets)
	if kind != CooldownTransient {
		return kind, prior.Strikes, resets
	}
	strikes := strike(prior, now)
	if !resets.IsZero() && resets.After(now.Add(transientWait(strikes))) {
		resets = time.Time{}
	}
	return kind, strikes, resets
}

// bench updates the status verdict, kind, and transient strike tracking, returning the reset time.
func (s *Status) bench(code int, failure *provider.APIError, reason provider.Reason, resets, now time.Time) time.Time {
	kind, strikes, resets := benching(*s, code, failure, reason, resets, now)
	s.Verdict, s.Unverified, s.Kind = reason, reason == provider.ReasonBilling && failure.Unverified, kind
	if kind == CooldownTransient {
		s.Strikes, s.Struck = strikes, now
	}
	return resets
}

// ttl returns the cooldown duration when no reset time is given, shortening non-billing waits when sole is true.
func ttl(s Status, sole bool) time.Duration {
	if s.signInRefused() {
		return ttlAuth
	}
	if s.Kind == CooldownTransient {
		brief := transientWait(s.Strikes)
		if sole {
			return min(brief, ttlSole)
		}
		return brief
	}
	base := ttlDefault
	if s.Code == 429 {
		base = ttlLimit
	}
	billing := s.Verdict == provider.ReasonBilling
	if billing && s.Unverified && s.Code != 402 {
		return min(base, ttlSole)
	}
	if sole && s.Code != 402 && !(billing && !s.Unverified) {
		return min(base, ttlSole)
	}
	return base
}

// signInRefused reports whether the status reflects an authentication refusal.
func (s Status) signInRefused() bool {
	return s.Code == 401 || s.Code == 0 && (s.Verdict == provider.ReasonAuth || s.Verdict == provider.ReasonAuthPermanent)
}

// Masked redacts known secrets and any credential-shaped tokens from text regardless of redaction settings.
func Masked(text string, secrets ...string) string {
	if strings.TrimSpace(text) == "" {
		return text
	}
	return redact.Text("", redact.Known(text, secrets...), redact.Mode{Force: true})
}

// secrets collects all secrets associated with account and credential that might be echoed in an error.
func secrets(account Account, credential Credential, used string) []string {
	out := []string{used, credential.APIKey}
	if plain, changed := ASCIIKey(credential.APIKey); changed {
		out = append(out, plain)
	}
	for name, value := range credential.Headers {
		out = append(out, redact.Carried(map[string][]string{name: {value}})...)
	}
	return append(out, kept(account)...)
}

// kept collects secret values stored in account config or linked environment variables.
func kept(account Account) []string {
	var out []string
	if account.Name == "" {
		for _, name := range account.Provider.Spec.KeyEnvNames() {
			if value, ok := account.Fields.LookupEnv(name); ok {
				out = append(out, value)
			}
		}
		return out
	}
	out = append(out, account.Fields.GetString(providerconfig.APIKeyField))
	if linked := strings.TrimSpace(account.Fields.GetString(providerconfig.KeyEnv)); linked != "" {
		if value, ok := account.Fields.LookupEnv(linked); ok {
			out = append(out, value)
		}
	}
	for _, field := range account.Provider.Spec.AccountFields() {
		if field.Secret {
			out = append(out, account.Fields.GetString(field.Key))
		}
	}
	return out
}

// codeField extracts an error code or type field from JSON-formatted error text.
var codeField = lazyRegexp(`"(?:code|type|error)"\s*:\s*"([a-z_]+)"`)

// reasonOf extracts a normalized error code from failure's code, JSON body, or message text.
func reasonOf(failure *provider.APIError) string {
	if code := strings.TrimSpace(failure.Code); code != "" {
		return strings.ToLower(code)
	}
	payload := failure.Body
	if inner, ok := payload["error"].(map[string]any); ok {
		payload = inner
	}
	for _, field := range []string{"code", "type", "error"} {
		if text, ok := payload[field].(string); ok && strings.TrimSpace(text) != "" {
			return strings.ToLower(strings.TrimSpace(text))
		}
	}
	if m := codeField().FindStringSubmatch(failure.Message); m != nil {
		return m[1]
	}
	return ""
}

// resets returns the reset timestamp from failure, or fallback if none is stated.
func resets(failure *provider.APIError, fallback time.Time) time.Time {
	if failure.RetryAfter > 0 {
		return time.Now().Add(failure.RetryAfter)
	}
	if delay, ok := Delay(failure.Message); ok {
		return time.Now().Add(delay)
	}
	return fallback
}

// Reset time patterns ordered from most specific (explicit delay fields) to general (duration phrases and timestamps).
var (
	quotaDelay    = lazyRegexp2(`quotaResetDelay[:\s"]+(\d+(?:\.\d+)?)(ms|s)`, regexp2.IgnoreCase)
	retryAfter    = lazyRegexp2(`retry\s+(?:after\s+)?(\d+(?:\.\d+)?)\s*(?:sec|secs|seconds|s\b)`, regexp2.IgnoreCase)
	resetsSeconds = lazyRegexp2(`resets_in_seconds\W{1,4}(\d+(?:\.\d+)?)`, regexp2.IgnoreCase)
	resetsIn      = lazyRegexp2(`(?:resets?|try\s+again|retry|available(?:\s+again)?)\s+(?:in|after)\s+`+
		`(?:(\d+(?:\.\d+)?)\s*(?:d|day|days)(?![a-z])\s*,?\s*)?`+
		`(?:(\d+(?:\.\d+)?)\s*(?:h|hr|hrs|hour|hours)(?![a-z])\s*,?\s*)?`+
		`(?:(\d+(?:\.\d+)?)\s*(?:m|min|mins|minute|minutes)(?![a-z])\s*,?\s*)?`+
		`(?:(\d+(?:\.\d+)?)\s*(?:s|sec|secs|second|seconds)(?![a-z]))?`+
		`(?:(\d+(?:\.\d+)?)\s*(?:ms|msec|milliseconds)(?![a-z]))?`, regexp2.IgnoreCase)
	resetsAt = lazyRegexp2(`(?:resets?|try\s+again|retry|available(?:\s+again)?)\s+(?:at|on)\s+`+
		`(?:(\d{4}-\d{2}-\d{2}[t ]\d{1,2}:\d{2}(?::\d{2}(?:\.\d+)?)?(?:z|[+-]\d{2}:?\d{2})?)`+
		`|(\d{1,2})(?::(\d{2}))?\s*(am|pm|a\.m\.|p\.m\.)?(?:\s*\(?(utc|gmt|z)\)?)?)(?![\d:])`, regexp2.IgnoreCase)
)

// lazyRegexp2 returns an accessor that compiles expr with options on first use and returns the same regexp on every call.
func lazyRegexp2(expr string, options regexp2.RegexOptions) func() *regexp2.Regexp {
	return sync.OnceValue(func() *regexp2.Regexp { return regexp2.MustCompile(expr, options) })
}

// Delay parses a rate-limit wait duration from message, returning false if none is found.
func Delay(message string) (time.Duration, bool) {
	if message == "" {
		return 0, false
	}
	ways := []struct {
		re   *regexp2.Regexp
		wait func(m *regexp2.Match) (float64, bool)
	}{
		{quotaDelay(), func(m *regexp2.Match) (float64, bool) {
			value := number(group(m, 1))
			if strings.EqualFold(group(m, 2), "ms") {
				value /= 1000
			}
			return value, true
		}},
		{retryAfter(), func(m *regexp2.Match) (float64, bool) { return number(group(m, 1)), true }},
		{resetsSeconds(), func(m *regexp2.Match) (float64, bool) { return number(group(m, 1)), true }},
		{resetsIn(), spanOf},
		{resetsAt(), instantOf},
	}
	for _, way := range ways {
		for m, _ := way.re.FindStringMatch(message); m != nil; m, _ = way.re.FindNextMatch(m) {
			if seconds, ok := way.wait(m); ok {
				return time.Duration(seconds * float64(time.Second)), true
			}
		}
	}
	return 0, false
}

// spanOf converts matched day, hour, minute, second, and millisecond captures into seconds.
func spanOf(m *regexp2.Match) (float64, bool) {
	parts := [5]string{group(m, 1), group(m, 2), group(m, 3), group(m, 4), group(m, 5)}
	if parts == [5]string{} {
		return 0, false
	}
	return number(parts[0])*86400 + number(parts[1])*3600 + number(parts[2])*60 + number(parts[3]) + number(parts[4])/1000, true
}

// instantOf computes seconds until a matched ISO timestamp or clock time.
func instantOf(m *regexp2.Match) (float64, bool) {
	now := time.Now()
	if iso := group(m, 1); iso != "" {
		when, ok := isoInstant(iso)
		if !ok {
			return 0, false
		}
		return max(0, when.Sub(now).Seconds()), true
	}
	hour, minute, meridiem, utc := group(m, 2), group(m, 3), group(m, 4), group(m, 5)
	if minute == "" && meridiem == "" {
		return 0, false
	}
	h, mins := int(number(hour)), int(number(minute))
	if meridiem != "" {
		if h < 1 || h > 12 {
			return 0, false
		}
		h %= 12
		if strings.HasPrefix(strings.ToLower(meridiem), "p") {
			h += 12
		}
	}
	if h > 23 || mins > 59 {
		return 0, false
	}
	zone := time.UTC
	if utc == "" {
		_, offset := now.Zone()
		zone = time.FixedZone("", offset)
	}
	local := now.In(zone)
	when := time.Date(local.Year(), local.Month(), local.Day(), h, mins, 0, 0, zone)
	if !when.After(local) {
		when = when.Add(24 * time.Hour)
	}
	return when.Sub(local).Seconds(), true
}

// isoInstant parses an ISO-8601 timestamp, treating naive timestamps as local time.
func isoInstant(text string) (time.Time, bool) {
	text = strings.ReplaceAll(strings.ToUpper(text), " ", "T")
	_, clock, ok := strings.Cut(text, "T")
	if !ok || len(clock) < 3 || clock[2] != ':' {
		return time.Time{}, false
	}
	for _, layout := range []string{"2006-01-02T15:04:05Z07:00", "2006-01-02T15:04:05Z0700", "2006-01-02T15:04Z07:00", "2006-01-02T15:04Z0700"} {
		if when, err := time.Parse(layout, text); err == nil {
			return when, true
		}
	}
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02T15:04"} {
		if when, err := time.ParseInLocation(layout, text, time.Local); err == nil {
			return when, true
		}
	}
	return time.Time{}, false
}

// group returns the matched capture group text, or "" if unmatched.
func group(m *regexp2.Match, i int) string {
	if g := m.GroupByNumber(i); g != nil && len(g.Captures) > 0 {
		return g.String()
	}
	return ""
}

// number parses a matched decimal number, normalizing Unicode decimal digits.
func number(text string) float64 {
	var b strings.Builder
	for _, r := range text {
		if r == '.' {
			b.WriteRune(r)
			continue
		}
		b.WriteRune('0' + rune(digit(r)))
	}
	value, _ := strconv.ParseFloat(b.String(), 64)
	return value
}

// digit returns the numeric value (0-9) of a Unicode decimal digit rune.
func digit(r rune) int {
	if r >= '0' && r <= '9' {
		return int(r - '0')
	}
	for _, span := range unicode.Nd.R16 {
		if lo, hi := rune(span.Lo), rune(span.Hi); r >= lo && r <= hi && span.Stride == 1 {
			return int(r-lo) % 10
		}
	}
	for _, span := range unicode.Nd.R32 {
		if lo, hi := rune(span.Lo), rune(span.Hi); r >= lo && r <= hi && span.Stride == 1 {
			return int(r-lo) % 10
		}
	}
	return 0
}
