// HTTP steps every part of icebath takes the same way
package httpx

import (
	"errors"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Wait a Retry-After value asks for: seconds, or an HTTP or mail date to wait until, never less than nothing. false when it asks none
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

// Whether a failed status of an OpenAI style API is worth another try: as its x-should-retry header says, otherwise a timeout, conflict,
// rate limit or failure of the service
func Retried(status int, h http.Header) bool {
	switch h.Get("x-should-retry") {
	case "true":
		return true
	case "false":
		return false
	}
	return status == 408 || status == 409 || status == 429 || status >= 500
}

// Wait before the next try of an OpenAI style API: what Retry-After asks within a minute, otherwise half a second doubling with each try up
// to 8 seconds, a quarter of it random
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

// Message a JSON error body of an API carries for a person, in the shapes services give it: error.message, error as text, message, detail
// or error_description. Empty when the body holds none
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

// What went wrong reaching or listening at an address, without the address or the URL the error repeats: what is said beside the address
// as a user wrote it, which may name a variable as ${NAME} whose value no message shows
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

// Error with an address said as a user is told it: where a setting writes the start of an address with a reference, as shown, every place
// the text of the error holds the start it comes to, used, holds it as written instead, and a request that failed says what went wrong
// without the address the network repeats, so no error shows the value of a variable a setting names. Any host of the address left in the
// text is said as the address written. The error itself when the two are the same or either is empty. What it wraps is kept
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

// Error whose text says an address as written
type said struct {
	err  error
	text string
}

func (s *said) Error() string { return s.text }
func (s *said) Unwrap() error { return s.err }

// Whether the host is this machine's loopback: localhost, a name under .localhost or a loopback address, brackets around one dropped
func Loopback(host string) bool {
	host = strings.Trim(strings.ToLower(host), "[]")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
