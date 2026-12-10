package credentials

import (
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// Kinds of a bench, kept beside it so a bench read again keeps the length the refusal earned: the provider named when the limit lifts, an
// allowance is spent with no time given (the long bench), a throttle that names nothing (a short backoff growing with each repeat), or a
// plan that lacks a model (a bench of that model alone)
const (
	CooldownWindow      = "window"
	CooldownQuota       = "quota"
	CooldownTransient   = "transient"
	CooldownEntitlement = "entitlement"
)

// How long a throttle that names no reset benches a key: 30 seconds, then 2 minutes, then 5 minutes for each repeat on it, and how long a
// key stays quiet before its repeats count from the first again
var transientBackoff = [3]time.Duration{30 * time.Second, 2 * time.Minute, 5 * time.Minute}

const streakReset = 15 * time.Minute

// The verdict the pool recovers by: the classifier's reason, otherwise the one the HTTP status or the failure kind implies for a failure no
// classifier read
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

// The kind of bench a refusal earns from its HTTP status, the verdict and when the refusal says its limit lifts, empty for a refusal that is
// no limit, whose length the table of ttl gives. A throttle the provider says passes while the account's own windows stand open is
// transient whatever else it states
func benchKind(code int, failure *provider.APIError, reason provider.Reason, resets time.Time) string {
	switch {
	case failure.WindowOpen:
		return CooldownTransient
	case !resets.IsZero():
		return CooldownWindow
	case reason == provider.ReasonBilling && failure.Unverified:
		// A billing verdict read from a body that a content filter also sends keeps its own short bench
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

// Words that name the output tokens the account's credit covers, as a credit-limited refusal states them: "can only afford 56272"
var affordable = regexp.MustCompile(`(?i)can only afford\s+([0-9][0-9,]*)`)

// How far below the output tokens the credit covers a lowered cap stays, and the fewest a lowered cap asks for
const (
	affordMargin = 64
	affordFloor  = 512
)

// Affordable returns the output cap a credit-limited refusal leaves room for: the output tokens its words name the credit covering, kept
// 64 below that. false when the words name none, or when that cap is under 512 tokens and too small for a useful reply
func Affordable(message string) (int, bool) {
	found := affordable.FindStringSubmatch(message)
	if found == nil {
		return 0, false
	}
	covered, err := strconv.Atoi(strings.ReplaceAll(found[1], ",", ""))
	if err != nil || covered-affordMargin < affordFloor {
		return 0, false
	}
	return covered - affordMargin, true
}

// The count of a transient bench on the key: one more than the last, unless the key has been quiet for streakReset
func strike(status Status, now time.Time) int {
	if status.Struck.IsZero() || now.Sub(status.Struck) > streakReset {
		return 1
	}
	return status.Strikes + 1
}

// How long the transient bench of the given count lasts, a count below one read as the first
func transientWait(strikes int) time.Duration {
	step := max(strikes, 1)
	return transientBackoff[min(step, len(transientBackoff))-1]
}

// The kind of a bench of the key, the count of its transient benches and when it ends as the refusal states it: a transient bench counts
// its repeat on the status given, and keeps a stated reset only when it ends before its own short bench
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

// Records the bench of the account on its status: the verdict and the kind, and for a transient bench its count. Gives when the bench ends
// as the refusal states it
func (s *Status) bench(code int, failure *provider.APIError, reason provider.Reason, resets, now time.Time) time.Time {
	kind, strikes, resets := benching(*s, code, failure, reason, resets, now)
	s.Verdict, s.Unverified, s.Kind = reason, reason == provider.ReasonBilling && failure.Unverified, kind
	if kind == CooldownTransient {
		s.Strikes, s.Struck = strikes, now
	}
	return resets
}

// How long a bench lasts when the provider didn't say when it ends, by the refusal, the kind of the bench and whether the account has
// another to move to: an auth refusal is tried again soon, a throttle backs off by its count, a spent allowance or another refusal waits
// an hour, and an account with nothing else to move to waits a minute unless it is out of credit. A billing verdict read from an ambiguous
// body waits a minute too, unless the provider answered with HTTP status 402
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

// Whether the bench is of a refused sign-in: HTTP status 401, or an auth verdict a stream gave with no status, which stands for one
func (s Status) signInRefused() bool {
	return s.Code == 401 || s.Code == 0 && (s.Verdict == provider.ReasonAuth || s.Verdict == provider.ReasonAuthPermanent)
}

// Masked returns the text with every secret given masked, the longest first and each of at least eight characters, then with every
// credential shape masked as a boundary that never keeps a raw secret masks them, whatever a profile's redaction setting says
func Masked(text string, secrets ...string) string {
	if strings.TrimSpace(text) == "" {
		return text
	}
	return redact.Text("", redact.Known(text, secrets...), redact.Mode{Force: true})
}

// Secrets a refusal of the account may echo back: the key the refused request went out with, the credential's key and the secrets of its
// headers, and every secret the account's settings hold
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

// Secrets the account's settings hold: its key, the value of the variable it reads its key from, and every secret field of its kind. For
// the credential outside the accounts, the values of the variables its kind reads a key from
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

// Error code a refusal names in its body, such as invalid_grant or rate_limit_exceeded
var codeField = regexp.MustCompile(`"(?:code|type|error)"\s*:\s*"([a-z_]+)"`)

// The error code the refusal names, which tells a credential refused for good: the code its reply states, then the code, type or error
// text of its error object, or of the body itself when it has none, then one its message carries. Empty when it names none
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
	if m := codeField.FindStringSubmatch(failure.Message); m != nil {
		return m[1]
	}
	return ""
}

// When a refusal says its limit lifts, otherwise the fallback
func resets(failure *provider.APIError, fallback time.Time) time.Time {
	if failure.RetryAfter > 0 {
		return time.Now().Add(failure.RetryAfter)
	}
	if delay, ok := Delay(failure.Message); ok {
		return time.Now().Add(delay)
	}
	return fallback
}

// The ways a refusal's text says when its limit lifts, tried in order: a stated quota reset delay, an explicit retry after a number of
// seconds, a resets_in_seconds field written into the text, a span to wait (resets, try again, retry or available again, in or after so many
// days, hours, minutes, seconds and milliseconds, a unit never running into a letter), and a stated instant (resets, try again, retry or
// available again, at or on an ISO time or a clock time)
var (
	quotaDelay    = regexp2.MustCompile(`quotaResetDelay[:\s"]+(\d+(?:\.\d+)?)(ms|s)`, regexp2.IgnoreCase)
	retryAfter    = regexp2.MustCompile(`retry\s+(?:after\s+)?(\d+(?:\.\d+)?)\s*(?:sec|secs|seconds|s\b)`, regexp2.IgnoreCase)
	resetsSeconds = regexp2.MustCompile(`resets_in_seconds\W{1,4}(\d+(?:\.\d+)?)`, regexp2.IgnoreCase)
	resetsIn      = regexp2.MustCompile(`(?:resets?|try\s+again|retry|available(?:\s+again)?)\s+(?:in|after)\s+`+
		`(?:(\d+(?:\.\d+)?)\s*(?:d|day|days)(?![a-z])\s*,?\s*)?`+
		`(?:(\d+(?:\.\d+)?)\s*(?:h|hr|hrs|hour|hours)(?![a-z])\s*,?\s*)?`+
		`(?:(\d+(?:\.\d+)?)\s*(?:m|min|mins|minute|minutes)(?![a-z])\s*,?\s*)?`+
		`(?:(\d+(?:\.\d+)?)\s*(?:s|sec|secs|second|seconds)(?![a-z]))?`+
		`(?:(\d+(?:\.\d+)?)\s*(?:ms|msec|milliseconds)(?![a-z]))?`, regexp2.IgnoreCase)
	resetsAt = regexp2.MustCompile(`(?:resets?|try\s+again|retry|available(?:\s+again)?)\s+(?:at|on)\s+`+
		`(?:(\d{4}-\d{2}-\d{2}[t ]\d{1,2}:\d{2}(?::\d{2}(?:\.\d+)?)?(?:z|[+-]\d{2}:?\d{2})?)`+
		`|(\d{1,2})(?::(\d{2}))?\s*(am|pm|a\.m\.|p\.m\.)?(?:\s*\(?(utc|gmt|z)\)?)?)(?![\d:])`, regexp2.IgnoreCase)
)

// Delay returns the wait that a refusal's text gives before its limit lifts: the first way of saying it that the text holds, and of its
// matches the first that names a wait, so a text that says "try again in a moment" and then "resets in 8 hours" gives the 8 hours. An
// instant already past gives no wait at all. false when the text doesn't say
func Delay(message string) (time.Duration, bool) {
	if message == "" {
		return 0, false
	}
	ways := []struct {
		re   *regexp2.Regexp
		wait func(m *regexp2.Match) (float64, bool)
	}{
		{quotaDelay, func(m *regexp2.Match) (float64, bool) {
			value := number(group(m, 1))
			if strings.EqualFold(group(m, 2), "ms") {
				value /= 1000
			}
			return value, true
		}},
		{retryAfter, func(m *regexp2.Match) (float64, bool) { return number(group(m, 1)), true }},
		{resetsSeconds, func(m *regexp2.Match) (float64, bool) { return number(group(m, 1)), true }},
		{resetsIn, spanOf},
		{resetsAt, instantOf},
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

// Seconds a span to wait names, in its days, hours, minutes, seconds and milliseconds. false for one with no number of a unit
func spanOf(m *regexp2.Match) (float64, bool) {
	parts := [5]string{group(m, 1), group(m, 2), group(m, 3), group(m, 4), group(m, 5)}
	if parts == [5]string{} {
		return 0, false
	}
	return number(parts[0])*86400 + number(parts[1])*3600 + number(parts[2])*60 + number(parts[3]) + number(parts[4])/1000, true
}

// Seconds until the instant a stated reset names. An ISO time with no zone is a local time, and one already past is no wait. A clock time
// is its next occurrence, in UTC when the text says so and otherwise at this computer's present offset from UTC; one with neither minutes
// nor am or pm is a bare number, such as "resets at 5 requests", and no time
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

// Instant an ISO time names: a date, T or a space, a two digit hour, minutes, optional seconds with any fraction, and an optional zone,
// Z or an offset with or without its colon. One with no zone is a local time. false for one that names no valid time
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

// Text of the numbered group of a match, empty when the group took no part in it
func group(m *regexp2.Match, i int) string {
	if g := m.GroupByNumber(i); g != nil && len(g.Captures) > 0 {
		return g.String()
	}
	return ""
}

// Value of a number the patterns matched, its digits read in any script as Python reads a decimal digit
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

// Value of a decimal digit of any script: its place in the run of ten that Unicode keeps each script's digits in, from zero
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
