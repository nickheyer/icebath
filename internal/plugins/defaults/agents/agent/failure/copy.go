package failure

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Automated closes an interrupted automated turn (such as a scheduled job or background task) without prompting to retry.
const Automated = "An automated message was interrupted and was not run again. Some of its actions may already have run, so check what " +
	"they did."

// Standard recovery hints for provider vs. internal loop failures.
const (
	nextRetry = "Wait a minute and send /retry, or pick another model with /model."
	nextLoop  = "Your message is saved. Send “continue” to try again, or start a new session with /new. If it happens again, run /doctor " +
		"and share the details."
)

// Dropping is appended to Exhausted when a proxy or CDN repeatedly drops the streaming connection.
const Dropping = "The connection kept dropping while the model was writing. This often happens when it writes a very large file in one " +
	"go. Ask the agent to write the file in smaller parts."

// Exhausted formats the failure message when all retries and fallbacks fail. alone reports whether the session has no fallback models
// configured, and said, when not empty, takes the place of the provider error message.
func Exhausted(reason provider.Reason, label string, tries int, resets time.Time, err error, alone bool, said string) string {
	label = cmp.Or(strings.TrimSpace(label), "The provider")
	tries = max(tries, 1)
	if cut, ok := errors.AsType[*transport.LifetimeError](err); ok {
		on := "on all " + strs.Count(tries, "try")
		if tries == 1 {
			on = "on a single try"
		}
		return fmt.Sprintf("The reply was still streaming when the stream duration limit of %s cut it, %s. Raise %s in /settings, or "+
			"clear it to turn the limit off, if this model streams this long.", strs.Span(cut.Cap.Round(time.Second)), on,
			transportconfig.StreamMaxLifetime)
	}
	failure, _ := errors.AsType[*provider.APIError](err)
	if reason == "" && failure != nil {
		reason = ReasonOf(failure)
	}
	limited := reason == provider.ReasonRateLimit || reason == provider.ReasonUpstreamRateLimit
	first := tries == 1 && limited
	every, some, after := "on all "+strs.Count(tries, "try"), "across "+strs.Count(tries, "try"), "after "+strs.Count(tries, "try")
	if tries == 1 {
		every, some, after = "on a single try", "on a single try", "after a single try"
	}
	var lead string
	switch {
	case first:
		lead = label + " is limiting requests right now."
	case limited:
		lead = label + " rate-limited all " + strs.Count(tries, "try") + "."
	case reason == provider.ReasonOverloaded:
		lead = label + " said it was overloaded " + every + "."
	case reason == provider.ReasonServerError:
		lead = label + " returned a server error " + every + "."
	case reason == provider.ReasonTimeout:
		lead = label + " did not answer in time " + some + "."
	case reason == provider.ReasonEmpty, reason == provider.ReasonIncomplete:
		lead = label + " sent back no answer " + every + "."
	default:
		lead = label + " did not answer " + after + "."
	}
	next := "It looks unavailable at the moment. " + nextRetry
	now := time.Now()
	if left := resets.Sub(now); !resets.IsZero() && (left >= 2*time.Minute || first && left > 0) {
		next = "Its limit resets at " + clock(resets, now, nil) + ", in " + wait(left) + ". Send /retry after that, or pick another model with /model."
	}
	text := lead + " " + next
	if alone {
		text += " Add a fallback model to " + agentconfig.Fallbacks + " in /settings and it takes over next time."
	}
	switch said = strings.TrimSpace(said); {
	case said != "":
		text += "\n\n" + label + " said: " + strs.Sentence(said)
	case failure != nil && failure.Own:
		// Own failures come from icebath itself rather than the provider.
		if own := strs.Sentence(failure.Message); own != "" {
			text += "\n\n" + own
		}
	case failure != nil:
		if said = told(failure); said != "" {
			text += "\n\n" + label + " said: " + strs.Sentence(said)
		}
	}
	if failure != nil && dropping(failure) {
		text += "\n\n" + Dropping
	}
	return text
}

// Refused formats a non-retryable provider refusal message using auth ("oauth" or "api_key"), failure reason, and an optional model suggestion.
func Refused(failure *provider.APIError, label, model, auth, suggestion string) string {
	label, model = cmp.Or(strings.TrimSpace(label), "The provider"), cmp.Or(strings.TrimSpace(model), "the model")
	if failure == nil {
		return label + " refused the request, and retrying won't help. Pick another model with /model, or see the details in /logs."
	}
	reason := ReasonOf(failure)
	if reason == provider.ReasonContentPolicy {
		return Filtered(label, told(failure))
	}
	var body string
	signIn, _ := errors.AsType[*credentials.AuthError](failure)
	switch {
	case signIn != nil && signIn.Code == credentials.Discontinued:
		body = label + " did not accept your saved sign-in, so the model can't be reached. " +
			strs.Filled(strs.Full(signIn.Message), "This sign-in can no longer be renewed. Connect the provider another way in /providers.")
	case reason == provider.ReasonAuth, reason == provider.ReasonAuthPermanent:
		if auth == string(provider.AuthOAuth) {
			body = label + " did not accept your sign-in, so the model can't be reached. " + credentials.Relogin(label)
		} else {
			body = label + " did not accept your API key, so the model can't be reached. Change the key in /providers."
		}
	default:
		body = label + " refused the request, and retrying won't help. Pick another model with /model, or see the details in /logs."
		if words, ok := refusal(reason, label, model); ok {
			body = words
		}
		if reason == provider.ReasonModelNotFound && strings.TrimSpace(suggestion) != "" {
			body += " If you typed the name yourself, it may be missing its vendor prefix: did you mean " + strings.TrimSpace(suggestion) + "?"
		}
	}
	if failure.Own {
		if own := strs.Sentence(failure.Message); own != "" {
			body += "\n\n" + own
		}
	} else if said := told(failure); said != "" {
		body += "\n\n" + label + " said: " + strs.Sentence(said)
	}
	if line := limitReset(reason, failure, time.Now()); line != "" {
		body += "\n\n" + line
	}
	return body
}

// limitReset formats the rate-limit reset sentence from RetryAfter or the error message (upstream _stamp_limit_reset).
func limitReset(reason provider.Reason, failure *provider.APIError, now time.Time) string {
	switch reason {
	case provider.ReasonRateLimit, provider.ReasonUpstreamRateLimit, provider.ReasonBilling:
	default:
		return ""
	}
	wait := failure.RetryAfter
	if wait <= 0 {
		wait, _ = credentials.Delay(failure.Message)
	}
	if wait <= 0 {
		return ""
	}
	return Resets(now.Add(wait), now)
}

// refusal returns the refusal message for a non-retryable provider.Reason, and reports whether the reason has its own message.
func refusal(reason provider.Reason, label, model string) (string, bool) {
	switch reason {
	case provider.ReasonReasoningConfig:
		return label + " refused the reasoning effort set for " + model + ". Pick a supported effort with /reasoning, or set one for every " +
			"session that uses this model with /reasoning <level> --model.", true
	case provider.ReasonModelNotFound:
		return label + " does not have the model " + model + ". Pick another model with /model.", true
	case provider.ReasonFormat:
		return label + " refused this request as malformed, so the model did not answer. Start a new session with /new, or pick another " +
			"model with /model. If it keeps happening, run /doctor.", true
	case provider.ReasonRoleAlternation:
		return label + " needs your messages and the model's to take strict turns, and it refused the shape of this session. Start a new " +
			"session with /new, or pick another model with /model.", true
	case provider.ReasonCertificate:
		return "icebath could not verify the security certificate of " + label + ", so the connection was refused. A company proxy or an " +
			"outdated certificate store on this computer is the usual cause. See the details in /logs, or pick another provider with " +
			"/model.", true
	case provider.ReasonPolicyBlocked:
		return label + " refused this request because of a policy on your account, such as its data or privacy settings or a block the " +
			"model's upstream provider placed on the account, so the model did not answer and retrying won't help. Check the account with " +
			"the provider, or pick another model with /model.", true
	case provider.ReasonDataPolicy:
		return "This session contains content restricted by data-use limits, and " + model + " on " + label +
			" is not permitted, so nothing was sent. Pick another model with /model, or start a new session with /new. Sending it again " +
			"here is refused the same way.", true
	case provider.ReasonUpstreamBlocked:
		return "A firewall or proxy in front of " + label + " blocked the request before it reached the model, so your key is probably " +
			"fine. Set a custom User-Agent with /settings extra headers, check the proxy or firewall rules, or pick another provider with " +
			"/model.", true
	case provider.ReasonRegionBlocked:
		return label + " does not serve requests from the region this one came from, so " + model + " can't be reached from here. Your " +
			"key is fine. Pick a provider that serves your region with /model.", true
	case provider.ReasonGuardrail:
		return label + "'s prompt injection guard refused this request before it reached any model, so the key is fine. The guard reads " +
			"the entire request, tool output included, and retrying won't help. Change the guard or allow the phrase it matched in the " +
			"provider account's settings. The matched patterns are in the provider message below.", true
	case provider.ReasonBilling:
		return label + " reports the account is out of credit or usage for " + model + ", so retrying won't help until it has room again. " +
			"Add credit with the provider, or pick another model with /model.", true
	case provider.ReasonEntitlement:
		return label + " does not let this account use " + model + ". Pick another model with /model, or use an account that may in " +
			"/providers.", true
	case provider.ReasonImageTooLarge:
		return "The request was still over the size limit of " + label + " after its images were shrunk. Send smaller images, or pick " +
			"another model with /model.", true
	case provider.ReasonImageCorrupt:
		return label + " could not read an image in the request. Send the image again in another format, or pick another model with " +
			"/model.", true
	}
	return "", false
}

// Filtered formats a content-policy refusal message with recovery advice and the provider's text.
func Filtered(label, said string) string {
	label = cmp.Or(strings.TrimSpace(label), "The provider")
	text := label + "'s safety filter refused this request, so the model did not answer. Rewording it, removing any sensitive attachments, " +
		"or picking another model with /model can help."
	if said = strings.TrimSpace(said); said != "" {
		text += "\n\n" + label + " said: " + strs.Sentence(said)
	}
	return text
}

// Fields supplies template inputs for Site error messages.
type Fields struct {
	Model, Label, Detail string
	Tries, Limit         int
	Tokens, Window       int
}

// Site formats an agent-loop failure message for code, or returns "" if code has no template.
func Site(code Code, fields Fields) string {
	fields.Model, fields.Label = cmp.Or(strings.TrimSpace(fields.Model), "the model"), cmp.Or(strings.TrimSpace(fields.Label), "The provider")
	text, ok := site(code, fields)
	if !ok {
		return ""
	}
	if detail := strings.TrimSpace(fields.Detail); detail != "" && detailed(code) {
		text += "\n\nDetails: " + detail
	}
	return text
}

// detailed reports whether code appends Fields.Detail to the end of the formatted message.
func detailed(code Code) bool {
	switch code {
	case Invalid, Loop, LocalError, Host:
		return true
	}
	return false
}

// site fills the message template for an internal agent-loop failure code with f, and reports whether the code has a template.
func site(code Code, f Fields) (string, bool) {
	switch code {
	case Overflow:
		return "This session has grown too long for " + f.Model + ", and icebath couldn't summarize enough of it. Start a new session with " +
			"/new, which keeps this one, or try /compress again.\nA model with a bigger context window also works.", true
	case TooLarge:
		return "This session, including its attachments, is too large to send to " + f.Model + ", and icebath couldn't shrink it enough. " +
			"Start a new session with /new, which keeps this one, or try /compress again.", true
	case CompressionOff:
		return "This session is too long for " + f.Model + ", and icebath does not shorten long sessions because " + contextsconfig.Enabled +
			" is off. Type /compress to summarize it now, turn " + contextsconfig.Enabled + " on in /settings, start a new session with /new, " +
			"or pick a model with a bigger context window.", true
	case ServerRejected:
		return "The model server refused this request as too large, though the session only uses about " + strs.Thousands(f.Tokens) +
			" out of the " + strs.Thousands(f.Window) + " tokens that icebath expects " + f.Model + " to read, so summarizing would not " +
			"help. Another request on the same server may have been using its room, or the server runs " + f.Model + " with a smaller " +
			"context window.\nWait a moment and send /retry. If it keeps happening, check the context size set on the server.", true
	case Truncated:
		return "The model's reply was cut off at its output limit before it finished, so icebath did not run the unfinished action. " +
			"Nothing changed. Send “continue”, ask for the work in smaller steps, or raise the model's output limit.", true
	case Unreported:
		return "The model's action arrived cut off partway through, so icebath did not run it and nothing changed. The model did not " +
			"report reaching its output limit, so a dropped connection or a provider or proxy cutting the reply short is the likely cause. " +
			"Send /retry, and if it keeps happening, ask for the work in smaller steps.", true
	case DroppedCall:
		return "The connection to " + f.Label + " kept dropping while the model wrote a large action, so nothing ran. Check your network " +
			"and send /retry. Asking for the file in smaller parts also helps.", true
	case ClosedCall:
		return f.Label + " kept closing the stream before the model finished writing its action, without reporting an error, so nothing " +
			"ran. The provider or a proxy in front of it is likely cutting long replies short. Send /retry, or ask for the work in smaller " +
			"steps.", true
	case Invalid:
		times := strs.Count(max(f.Tries, 1), "time")
		return f.Label + " sent back an empty or broken reply " + times + ", so it is probably overloaded or limiting requests. " +
			nextRetry, true
	case Loop:
		return "icebath hit repeated errors and stopped this reply so it would not keep retrying. " + nextLoop, true
	case LocalError:
		return "icebath hit an internal error while handling the model's reply and stopped this reply. " + nextLoop, true
	case Shutdown:
		return "icebath was shutting down and stopped this reply. Your session is saved: reopen it and send your message again.", true
	case NoSummary:
		return "I ran out of steps for this reply after " + strs.Count(max(f.Limit, 1), "model call") + " before finishing, and couldn't " +
			"write a summary. Send “continue” to keep going, or raise " + agentconfig.MaxTurns + " in /settings.", true
	case Busy:
		return "This session is busy with another reply, so this message did not start. Send it again once that reply ends.", true
	case Backend:
		return "The connection to icebath dropped while this reply ran. Your session is saved: reconnect and send your message again.", true
	case Host:
		return "icebath failed while running this reply. Send your message again, and if it keeps failing, run /doctor.", true
	case Persistence:
		return "icebath couldn't save this session, so it stopped rather than lose your messages. Send your message again, and if it keeps " +
			"failing, run /doctor to check storage.", true
	}
	return "", false
}

// Resets formats the rate-limit reset time and rounded-up remaining wait, or returns "" if at has passed.
func Resets(at, now time.Time) string {
	if at.IsZero() || at.Sub(now) < time.Second {
		return ""
	}
	return "The limit resets at " + clock(at, now, nil) + ", in " + wait(at.Sub(now)) + "."
}

// clock formats at in loc, or in the server's local time when loc is nil: the time alone today, with the weekday within 7 days, and
// with the date otherwise.
func clock(at, now time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.Local
	}
	at = at.In(loc)
	now = now.In(loc)
	day := func(t time.Time) time.Time {
		year, month, date := t.Date()
		return time.Date(year, month, date, 0, 0, 0, 0, time.UTC)
	}
	switch days := day(at).Sub(day(now)) / (24 * time.Hour); {
	case days == 0:
		return at.Format("15:04")
	case days > 0 && days < 7:
		return at.Format("Monday 15:04")
	case at.Year() == now.Year():
		return at.Format("Jan 2 15:04")
	}
	return at.Format("Jan 2 2006 15:04")
}

// wait formats left in hours and rounded-up minutes (minimum 1m).
func wait(left time.Duration) string {
	minutes := max((int(left/time.Second)+59)/60, 1)
	if hours := minutes / 60; hours > 0 {
		return fmt.Sprintf("%dh %02dm", hours, minutes%60)
	}
	return fmt.Sprintf("%dm", minutes)
}

// Label returns the short status line for a non-retryable refusal reason, or false if none is defined.
func Label(reason provider.Reason) (string, bool) {
	switch reason {
	case provider.ReasonReasoningConfig:
		return "The provider refused the reasoning effort. Pick an effort it offers.", true
	case provider.ReasonContentPolicy:
		return "The provider's safety filter refused this request.", true
	case provider.ReasonUpstreamBlocked:
		return "A firewall or proxy in front of the provider blocked this request.", true
	case provider.ReasonRegionBlocked:
		return "The provider does not serve requests from your region for this model. The key was accepted: pick a provider that serves " +
			"your region with /model.", true
	case provider.ReasonGuardrail:
		return "The provider's prompt injection guard refused this request.", true
	case provider.ReasonCertificate:
		return "The provider's security certificate could not be verified.", true
	case provider.ReasonImageTooLarge:
		return "The request was still over the provider's size limit after its images were shrunk.", true
	}
	return "", false
}

// told extracts and masks the provider error message, stripping any leading HTTP status prefix.
func told(failure *provider.APIError) string {
	if failure == nil {
		return ""
	}
	return strings.TrimSpace(credentials.Masked(bare(failure)))
}

// bare strips a leading "HTTP <status>:" prefix from failure.Message.
func bare(failure *provider.APIError) string {
	text := strings.TrimSpace(failure.Message)
	if failure.StatusCode > 0 {
		text = strings.TrimSpace(strings.TrimPrefix(text, fmt.Sprintf("HTTP %d:", failure.StatusCode)))
	}
	return text
}

// kindReason returns the fallback Reason for an ErrorKind, used when no specific Reason is set, and reports whether the kind has a
// fallback.
func kindReason(kind provider.ErrorKind) (provider.Reason, bool) {
	switch kind {
	case provider.ErrAuth:
		return provider.ReasonAuth, true
	case provider.ErrRateLimit:
		return provider.ReasonRateLimit, true
	case provider.ErrQuota:
		return provider.ReasonBilling, true
	case provider.ErrContextOverflow:
		return provider.ReasonContextOverflow, true
	case provider.ErrModelNotFound:
		return provider.ReasonModelNotFound, true
	case provider.ErrServer:
		return provider.ReasonServerError, true
	case provider.ErrNetwork:
		return provider.ReasonTimeout, true
	case provider.ErrContentFilter:
		return provider.ReasonContentPolicy, true
	case provider.ErrEmptyResponse:
		return provider.ReasonEmpty, true
	case provider.ErrInvalidRequest:
		return provider.ReasonFormat, true
	}
	return "", false
}

// ReasonOf returns the explicit failure Reason, falling back to its ErrorKind mapping or ReasonUnknown.
func ReasonOf(failure *provider.APIError) provider.Reason {
	if failure == nil {
		return provider.ReasonUnknown
	}
	if failure.Reason != "" {
		return failure.Reason
	}
	if reason, ok := kindReason(failure.Kind); ok {
		return reason
	}
	return provider.ReasonUnknown
}

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// droppingWords matches error strings indicating a proxy, CDN, or network mid-stream disconnect.
var droppingWords = lazyRegexp(`(?i)connection lost|connection reset|connection closed|network connection|network error|terminated`)

// dropping reports whether a zero-status APIError looks like a mid-stream connection drop.
func dropping(failure *provider.APIError) bool {
	if failure.StatusCode != 0 {
		return false
	}
	text := failure.Message
	if failure.Err != nil {
		text += " " + failure.Err.Error()
	}
	return droppingWords().MatchString(text)
}
