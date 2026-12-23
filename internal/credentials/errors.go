package credentials

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// AuthError represents a sign-in or credential refresh failure.
type AuthError struct {
	// Provider kind ID.
	Provider string
	// Stable error code such as invalid_grant or device_code_timeout.
	Code    string
	Message string
	// Whether only a fresh sign-in can resolve the failure.
	Relogin bool
	// Requested retry delay, or zero if none.
	RetryAfter time.Duration
	Err        error
}

func (e *AuthError) Error() string { return e.Message }

func (e *AuthError) Unwrap() error { return e.Err }

// Failed constructs an AuthError with the given provider, code, message, relogin flag, and cause.
func Failed(provider, code, message string, relogin bool, cause error) *AuthError {
	return &AuthError{Provider: provider, Code: code, Message: message, Relogin: relogin, Err: cause}
}

// Expired is the error code returned when a device-code flow times out.
const Expired = "device_code_timeout"

// Stop classifies why a provider cannot accept requests.
type Stop int

const (
	// Missing account or credential; requires setup.
	StopUnset Stop = iota + 1
	// All usable accounts are waiting on rate limits.
	StopWaiting
	// All usable accounts are out of credit or over spend limit.
	StopBilling
	// All usable accounts were permanently refused and require re-authentication.
	StopSignIn
)

// Error codes for sign-in or refresh failures that re-authentication cannot fix.
const (
	RateLimited      = "rate_limited"
	ModelRateLimited = "model_rate_limited"
	Discontinued     = "sign_in_discontinued"
)

// passing is the error code for a transient provider outage.
const passing = "temporarily_unavailable"

// entitlements maps billing and subscription error codes to user-facing messages, or "" to use the provider message.
var entitlements = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"subscription_required": "This account does not have an active paid subscription. Buy or enable a subscription with the provider, then " +
			"try again.",
		"insufficient_credits": "This account's subscription credits are used up. Top them up or renew them with the provider, then try " +
			"again.",
		"subscription_expired":      "",
		"no_usable_credits":         "",
		"account_missing":           "",
		"member_spend_cap_exceeded": "",
	}
})

// Limited reports whether err is a rate-limit or quota failure rather than an auth error.
func Limited(err error) bool {
	if failure, ok := errors.AsType[*AuthError](err); ok {
		return !failure.Relogin && (failure.Code == RateLimited || failure.Code == ModelRateLimited)
	}
	unready, ok := errors.AsType[*Unready](err)
	return ok && unready.Stop == StopWaiting
}

// Entitlement reports whether code indicates a missing subscription, credit, or spend cap.
func Entitlement(code string) bool {
	_, ok := entitlements()[code]
	return ok
}

// Refused reports whether code indicates a permanently rejected credential.
func Refused(code string) bool {
	return terminal()[code]
}

// Explain formats a sign-in or refresh error into an actionable message for profile.
func Explain(err error, profile string) string {
	text, _ := explained(err, profile)
	return text
}

// explained formats err and reports whether a tailored remedy was applied.
func explained(err error, profile string) (string, bool) {
	if err == nil {
		return "", false
	}
	text := strs.Sentence(err.Error())
	failure, ok := errors.AsType[*AuthError](err)
	switch {
	case !ok:
		return text, false
	case Limited(err):
		return strs.Filled(text, "The provider is limiting this account.") + " Signing in again does not lift a limit, so try again " +
			retryIn(failure.RetryAfter, "once it lifts") + ".", true
	case failure.Code == Discontinued:
		// Discontinued messages already explain the replacement auth method.
		return strs.Filled(failure.Message, "This sign-in can't be renewed any more. Connect the provider another way in "+
			"/providers."), true
	case failure.Code == Expired:
		return strs.Filled(text, "The sign-in was not approved in time.") + " Sign in again " + signInPlace(profile) +
			" to get a new code.", true
	case failure.Relogin:
		return signInAgain(strs.Filled(text, "This sign-in can't be used any more."), profile), true
	case entitlements()[failure.Code] != "":
		return entitlements()[failure.Code], true
	case failure.Code == passing:
		return strs.Filled(text, "The provider can't take the sign-in right now.") + " Try again " +
			retryIn(failure.RetryAfter, "in a few seconds") + ".", true
	}
	return text, false
}

// retryIn formats a retry delay phrase using wait or fallback.
func retryIn(wait time.Duration, fallback string) string {
	if wait > 0 {
		return "in about " + strs.About(wait)
	}
	return fallback
}

// signInPlace returns the /providers instruction, including profile when non-default.
func signInPlace(name string) string {
	if name == "" || name == profile.Default {
		return "in /providers"
	}
	return "in /providers on profile " + name
}

// signInAt matches an existing sign-in instruction targeting a slash command.
var signInAt = lazyRegexp(`(?i)\bsign in\b[^.]*?\bin /[a-z]+`)

// signInAgain appends or qualifies a re-authentication location with the profile name.
func signInAgain(text, name string) string {
	at := signInAt().FindStringIndex(text)
	switch {
	case at == nil:
		return text + " Sign in again " + signInPlace(name) + "."
	case name == "" || name == profile.Default || strings.Contains(text, "on profile "):
		return text
	}
	return text[:at[1]] + " on profile " + name + text[at[1]:]
}

// Resets formats a reset timestamp in local time, or "" if zero.
func Resets(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	at = at.Local()
	now := time.Now().In(at.Location())
	day := func(t time.Time) time.Time {
		year, month, date := t.Date()
		return time.Date(year, month, date, 0, 0, 0, 0, time.UTC)
	}
	layout := "Jan 2 2006 15:04 MST"
	switch days := day(at).Sub(day(now)) / (24 * time.Hour); {
	case days == 0:
		layout = "15:04 MST"
	case days > 0 && days < 7:
		layout = "Monday 15:04 MST"
	case at.Year() == now.Year():
		layout = "Jan 2 15:04 MST"
	}
	return at.Format(layout)
}

// ErrCancelled is returned when the user cancels sign-in or closes the prompt.
var ErrCancelled = errors.New("The sign-in was cancelled.")

// Cancelled reports whether err resulted from user cancellation.
func Cancelled(err error) bool {
	return errors.Is(err, ErrCancelled) || errors.Is(err, context.Canceled) || errors.Is(err, io.EOF)
}

// Unreachable reports whether err is a network connectivity, DNS, or timeout failure.
func Unreachable(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := errors.AsType[*AuthError](err); ok {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	for _, code := range []syscall.Errno{syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.EHOSTUNREACH, syscall.ENETUNREACH, syscall.EPIPE, syscall.ETIMEDOUT} {
		if errors.Is(err, code) {
			return true
		}
	}
	_, network := errors.AsType[net.Error](err)
	_, address := errors.AsType[*url.Error](err)
	return network || address
}

// FailureLines formats a sign-in failure into actionable summary lines and optional details.
func FailureLines(err error, host string) []string {
	host = strings.TrimSpace(host)
	if host == "" {
		host = "the sign-in service"
	}
	switch {
	case Cancelled(err):
		return []string{"The sign-in was cancelled. Sign in again in /providers when ready."}
	case Unreachable(err):
		return []string{fmt.Sprintf("icebath could not reach %s, so the sign-in stopped. Check your internet connection or proxy, then sign in "+
			"again in /providers.", host), "  Details: " + err.Error()}
	}
	failure, ok := errors.AsType[*AuthError](err)
	if !ok {
		return []string{"The sign-in failed. Sign in again in /providers, or pick another provider there.", "  Details: " + err.Error()}
	}
	text, told := explained(err, "")
	switch {
	case failure.Code == Discontinued, failure.Code == Expired:
		return []string{text}
	case told:
		return []string{"The sign-in failed. " + text}
	}
	return []string{strings.TrimSpace("The sign-in failed. " + text), "Sign in again in /providers, or pick another provider there."}
}

// Relogin returns the user-facing prompt to sign in to title again.
func Relogin(title string) string {
	return "Sign in to " + title + " again in /providers."
}
