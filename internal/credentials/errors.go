package credentials

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Failure of a sign in or of the renewal of its credential, saying whether only signing in again can fix it
type AuthError struct {
	// Kind of provider it is of
	Provider string
	// Stable name of the failure, such as invalid_grant or device_code_timeout
	Code    string
	Message string
	// Only signing in again helps
	Relogin bool
	// Wait the provider asked for before trying again, zero when it asked none
	RetryAfter time.Duration
	Err        error
}

func (e *AuthError) Error() string { return e.Message }

func (e *AuthError) Unwrap() error { return e.Err }

// Failure of the provider's sign in with its code, wrapping the cause when there is one
func Failed(provider, code, message string, relogin bool, cause error) *AuthError {
	return &AuthError{Provider: provider, Code: code, Message: message, Relogin: relogin, Err: cause}
}

// Code a sign in that waited out its device code fails with
const Expired = "device_code_timeout"

// What stops a provider from taking a request, for a client that routes the refusal: setup, a wait, billing, or a new sign-in
type Stop int

const (
	// No account or credential it may use: the remedy is setup
	StopUnset Stop = iota + 1
	// Every account it may use waits out a limit
	StopWaiting
	// Every account it may use is out of credit or over its spending limit
	StopBilling
	// Every account it may use was refused for good and must sign in again
	StopSignIn
)

// Codes of a sign-in or renewal failure that no new sign-in fixes. The first two say the provider is rate limiting the credential or it is
// out of quota, so the credential still works and only time or another account helps. The last says the sign-in can't be renewed any
// more, with what to switch to in the failure's message
const (
	RateLimited      = "rate_limited"
	ModelRateLimited = "model_rate_limited"
	Discontinued     = "sign_in_discontinued"
)

// Code of a failure the provider says passes in a moment
const passing = "temporarily_unavailable"

// Codes a failure carries when the account lacks the subscription, credit or spending room a request needs, which no new sign-in brings,
// each with its own sentence when it has one. The provider's own words stand for a code with none
var entitlements = map[string]string{
	"subscription_required": "This account has no active paid subscription. Buy or turn on a subscription with the provider, then " +
		"try again.",
	"insufficient_credits": "This account's subscription credits are used up. Top them up or renew them with the provider, then try " +
		"again.",
	"subscription_expired":      "",
	"no_usable_credits":         "",
	"account_missing":           "",
	"member_spend_cap_exceeded": "",
}

// Whether the failure is a limit rather than a credential problem, so it never asks for a new sign-in: a sign-in or renewal the provider
// turned away with a rate limit or quota code, or a provider whose every account waits out a limit
func Limited(err error) bool {
	if failure, ok := errors.AsType[*AuthError](err); ok {
		return !failure.Relogin && (failure.Code == RateLimited || failure.Code == ModelRateLimited)
	}
	unready, ok := errors.AsType[*Unready](err)
	return ok && unready.Stop == StopWaiting
}

// Whether the code says the account lacks a subscription, credit or spending room, which no new sign-in brings
func Entitlement(code string) bool {
	_, ok := entitlements[code]
	return ok
}

// Whether the code says the provider refused the saved sign-in or key for good, rather than icebath being unable to read or renew it here
func Refused(code string) bool {
	return terminal[code]
}

// Sentence for a sign-in failure as a user acts on it: the limit as a limit, an entitlement code's own sentence, a passing outage with
// a retry, a dead sign-in with where to sign in again on this profile. The profile is the name of the profile the failure is of, empty
// for the default one. A failure that is not a sign-in's reads as it says
func Explain(err error, profile string) string {
	text, _ := explained(err, profile)
	return text
}

// Explain's sentence, and whether it says what to do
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
		// The message is the whole remedy: what to switch to, as a new sign-in can't fix it
		return strs.Filled(failure.Message, "This sign-in can't be renewed any more. Connect the provider another way in "+
			"/providers."), true
	case failure.Code == Expired:
		return strs.Filled(text, "The sign-in was not approved in time.") + " Sign in again " + signInPlace(profile) +
			" to get a new code.", true
	case failure.Relogin:
		return signInAgain(strs.Filled(text, "This sign-in can't be used any more."), profile), true
	case entitlements[failure.Code] != "":
		return entitlements[failure.Code], true
	case failure.Code == passing:
		return strs.Filled(text, "The provider can't take the sign-in right now.") + " Try again " +
			retryIn(failure.RetryAfter, "in a few seconds") + ".", true
	}
	return text, false
}

// When to try again: after the wait the provider asked for, otherwise as the fallback says
func retryIn(wait time.Duration, fallback string) string {
	if wait > 0 {
		return "in about " + strs.About(wait)
	}
	return fallback
}

// Where a provider is signed in again, on the profile named when it is not the default one
func signInPlace(name string) string {
	if name == "" || name == profile.Default {
		return "in /providers"
	}
	return "in /providers on the profile " + name
}

// Where a failure's own words send a user to sign in again, such as "Sign in to the provider again in /providers"
var signInAt = regexp.MustCompile(`(?i)\bsign in\b[^.]*?\bin /[a-z]+`)

// The failure's sentence with where to sign in again on the profile: the place its words name, with the profile when it is a named one,
// otherwise /providers
func signInAgain(text, name string) string {
	at := signInAt.FindStringIndex(text)
	switch {
	case at == nil:
		return text + " Sign in again " + signInPlace(name) + "."
	case name == "" || name == profile.Default || strings.Contains(text, "on the profile "):
		return text
	}
	return text[:at[1]] + " on the profile " + name + text[at[1]:]
}

// When a limit lifts, as a user reads it: the time alone today, the weekday within a week, the date otherwise, in local time with the
// zone's name. Empty for a zero time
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

// Sign in the user stopped, or whose prompt closed
var ErrCancelled = errors.New("The sign-in was cancelled.")

// Whether the sign in ended because the user stopped it
func Cancelled(err error) bool {
	return errors.Is(err, ErrCancelled) || errors.Is(err, context.Canceled) || errors.Is(err, io.EOF)
}

// Whether a failure is one of reaching the provider: a refused or reset connection, a name that doesn't resolve, a timeout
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

// Lines a failed sign in prints: why in words the user can act on, then the details when it didn't stop on its own. The sign-in is
// tried again in /providers
func FailureLines(err error, host string) []string {
	host = strings.TrimSpace(host)
	if host == "" {
		host = "the sign-in service"
	}
	switch {
	case Cancelled(err):
		return []string{"The sign-in was cancelled. Sign in again in /providers when you want to."}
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

// Sentence that tells where a provider is signed in again, the provider by the name a user knows it by, such as its label
func Relogin(title string) string {
	return "Sign in to " + title + " again in /providers."
}
