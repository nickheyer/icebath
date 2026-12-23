package report

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Outcome kinds of one report.
const (
	Stored    = "stored"
	Throttled = "throttled"
	Rejected  = "rejected"
	Failed    = "failed"
	Refused   = "refused"
)

// userAgent names the sender so edge filters that refuse library defaults let reports through.
const userAgent = "icebath-status-report/1"

// secondsMost caps a header's seconds before conversion so a huge value cannot overflow a Duration; the sender's own caps apply after.
const secondsMost = 1e9

// Outcome is how one report went.
type Outcome struct {
	Kind string
	// HTTP status of the reply, or 0 when none came back (network error, timeout)
	Code int
	// The receiver's Retry-After, set only on Throttled
	RetryAfter time.Duration
	// The receiver's Report-Interval, set only on Stored
	Interval time.Duration
}

// client returns an HTTP client that opens a new connection for every report (so no socket is reused across a machine suspend) and
// never follows a redirect.
func client(env httpx.Env) *http.Client {
	transport := httpx.Transport(env).Clone()
	transport.DisableKeepAlives = true
	return &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// post sends body to target within timeout and classifies the reply. It never logs the address, the credential, or an error's text,
// which can quote both. The reply body is not read: nothing in it changes what the sender does.
func post(ctx context.Context, sender *http.Client, target Target, body []byte, timeout time.Duration) Outcome {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target.url, bytes.NewReader(body))
	if err != nil {
		log.Debug().Str("why", fmt.Sprintf("%T", err)).Msg("status report: no reply")
		return Outcome{Kind: Failed}
	}
	request.Header.Set("Authorization", "Bearer "+target.credential)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", userAgent)
	response, err := sender.Do(request)
	if err != nil {
		log.Debug().Str("why", fmt.Sprintf("%T", err)).Msg("status report: no reply")
		return Outcome{Kind: Failed}
	}
	response.Body.Close()
	return classified(response.StatusCode, response.Header)
}

// classified reduces a reply to an Outcome.
func classified(code int, header http.Header) Outcome {
	switch {
	case code >= 200 && code < 300:
		return Outcome{Kind: Stored, Code: code, Interval: seconds(header.Get("Report-Interval"))}
	case code == http.StatusTooManyRequests || code == http.StatusServiceUnavailable:
		return Outcome{Kind: Throttled, Code: code, RetryAfter: seconds(header.Get("Retry-After"))}
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return Outcome{Kind: Rejected, Code: code}
	case code >= 500:
		return Outcome{Kind: Failed, Code: code}
	}
	return Outcome{Kind: Refused, Code: code}
}

// seconds reads Retry-After or Report-Interval as a positive whole number of seconds. An HTTP date, zero, and anything else read as 0,
// which the sender treats as no header at all.
func seconds(value string) time.Duration {
	text := strings.TrimSpace(value)
	if text == "" || strings.ContainsFunc(text, func(r rune) bool { return r < '0' || r > '9' }) {
		return 0
	}
	n, err := strconv.ParseFloat(text, 64)
	if err != nil && !math.IsInf(n, 1) {
		return 0
	}
	if n <= 0 {
		return 0
	}
	return time.Duration(min(n, secondsMost) * float64(time.Second))
}
