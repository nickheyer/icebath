// Package httpx provides shared HTTP helpers for retries, backoff, error formatting, and loopback checks.
package httpx

import (
	"errors"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/mail"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// RetryAfter parses a Retry-After header value (seconds or HTTP/mail date) into a non-negative duration.
func RetryAfter(value string) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if seconds, err := strconv.ParseFloat(value, 64); err == nil && !math.IsNaN(seconds) {
		if seconds*float64(time.Second) >= math.MaxInt64 {
			return time.Duration(math.MaxInt64), true
		}
		return time.Duration(max(seconds, 0) * float64(time.Second)), true
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(time.Until(at), 0), true
	}
	if at, err := mail.ParseDate(value); err == nil {
		return max(time.Until(at), 0), true
	}
	return 0, false
}

// Retried reports whether an OpenAI-style API response status and headers should be retried.
func Retried(status int, h http.Header) bool {
	switch h.Get("x-should-retry") {
	case "true":
		return true
	case "false":
		return false
	}
	return status == 408 || status == 409 || status == 429 || status >= 500
}

// Backoff computes the retry delay from retry-after headers (up to 60s) or exponential backoff with jitter.
func Backoff(attempt int, h http.Header) time.Duration {
	if h != nil {
		if ms, err := strconv.ParseFloat(h.Get("retry-after-ms"), 64); err == nil && ms > 0 && ms <= 60000 {
			return time.Duration(ms * float64(time.Millisecond))
		}
		if after, ok := RetryAfter(h.Get("retry-after")); ok && after > 0 && after <= time.Minute {
			return after
		}
	}
	wait := math.Min(0.5*math.Pow(2, float64(min(attempt, 1000))), 8) * (1 - 0.25*rand.Float64())
	return time.Duration(wait * float64(time.Second))
}

// Message extracts a human-readable error message from a decoded JSON error body.
func Message(body any) string {
	object, ok := body.(map[string]any)
	if !ok {
		return ""
	}
	if inner, ok := object["error"].(map[string]any); ok {
		if text := Message(inner); text != "" {
			return text
		}
	}
	for _, key := range []string{"message", "error", "detail", "error_description", "msg"} {
		if text, ok := object[key].(string); ok && strings.TrimSpace(text) != "" {
			return strings.TrimSpace(text)
		}
	}
	if details, ok := object["detail"].([]any); ok && len(details) > 0 {
		return Message(details[0])
	}
	return ""
}

// Unaddressed strips the URL and network address from err so callers can display the configured address without leaking expanded variable
// values.
func Unaddressed(err error) error {
	if failed, ok := errors.AsType[*url.Error](err); ok && failed.Err != nil {
		err = failed.Err
	}
	if op, ok := errors.AsType[*net.OpError](err); ok && op.Err != nil {
		err = op.Err
	}
	if wrong, ok := errors.AsType[*net.AddrError](err); ok {
		return errors.New(wrong.Err)
	}
	if lookup, ok := errors.AsType[*net.DNSError](err); ok {
		return errors.New(lookup.Err)
	}
	return err
}

// Said replaces occurrences of the expanded address used (and its host) in err with the unexpanded text shown, while stripping network
// addresses from wrapped URL errors. It preserves wrapped errors via Unwrap.
func Said(err error, used, shown string) error {
	if err == nil || used == "" || shown == "" || used == shown {
		return err
	}
	text := err.Error()
	if failed, ok := errors.AsType[*url.Error](err); ok && strings.HasPrefix(failed.URL, used) && failed.Err != nil {
		plain := failed.Op + " " + strconv.Quote(shown+strings.TrimPrefix(failed.URL, used)) + ": " + Unaddressed(failed.Err).Error()
		text = strings.Replace(text, failed.Error(), plain, 1)
	}
	text = strings.ReplaceAll(text, used, shown)
	if parsed, perr := url.Parse(used); perr == nil && parsed.Host != "" {
		for _, host := range []string{parsed.Host, parsed.Hostname()} {
			if host != "" && !strings.Contains(shown, host) {
				text = strings.ReplaceAll(text, host, shown)
			}
		}
	}
	if text == err.Error() {
		return err
	}
	return &said{err: err, text: text}
}

// said wraps err with a sanitized error message.
type said struct {
	err  error
	text string
}

func (s *said) Error() string { return s.text }
func (s *said) Unwrap() error { return s.err }

// Loopback reports whether host (with optional port, FQDN trailing dot, brackets, or IPv6 zone) is localhost, a .localhost subdomain, or a
// loopback IP address.
func Loopback(host string) bool {
	host = strings.TrimSpace(host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	trimmed := strings.TrimSuffix(strings.ToLower(host), ".")
	if trimmed == "localhost" || (len(trimmed) > len(".localhost") && strings.HasSuffix(trimmed, ".localhost")) {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Unmap().IsLoopback()
}
