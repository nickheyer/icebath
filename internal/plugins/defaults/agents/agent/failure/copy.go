package failure

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Automated closes a turn icebath started itself, such as a scheduled run or a background result, that ended without its own last word:
// nobody sent it, so nobody is asked to send it again
const Automated = "An automated message was interrupted and was not run again. Some of its actions may already have run, so check what " +
	"they did."

// What to do after a failure that the same request may get past once the provider recovers, and after one of icebath's own
const (
	nextRetry = "Wait a minute and send /retry, or pick another model with /model."
	nextLoop  = "Your message is saved. Send “continue” to try again, or start a new session with /new. If it happens again, run /doctor " +
		"and share the details."
)

// Dropping is what Exhausted advises, as its last paragraph, for a stream a proxy or CDN kept cutting while the model wrote
const Dropping = "The connection kept dropping while the model was writing. This often happens when it writes a very large file in one " +
	"go. Ask the agent to write the file in smaller parts."

// Exhausted returns the words of a request that failed on every try and every fallback model: what the provider did on each try, when its
// limit resets where it said and the reset is far enough off to name, and what to do. A reply the stream duration limit cut names that
// limit instead, since the provider was answering and neither a wait nor another model helps. A connection that kept dropping while the
// model wrote adds why that happens. alone is true when the session has no fallback model, and said is what the provider said, empty to
// take it from the failure in err. reason empty takes the failure's own
func Exhausted(reason provider.Reason, label string, tries int, resets time.Time, err error, alone bool, said string) string {
	label = cmp.Or(strings.TrimSpace(label), "The provider")
	tries = max(tries, 1)
	if cut, ok := errors.AsType[*transport.LifetimeError](err); ok {
		on := "on all " + strs.Count(tries, "try")
		if tries == 1 {
			on = "on its one try"
		}
		return fmt.Sprintf("The reply was still streaming when the stream duration limit of %s cut it, %s. Raise Stream duration under "+
			"Connections in /settings, or clear it to turn the limit off, if this model streams this long.", strs.Span(cut.Cap.Round(time.Second)),
			on)
	}
	failure, _ := errors.AsType[*provider.APIError](err)
	if reason == "" && failure != nil {
		reason = ReasonOf(failure)
	}
	limited := reason == provider.ReasonRateLimit || reason == provider.ReasonUpstreamRateLimit
	first := tries == 1 && limited
	every, some, after := "on all "+strs.Count(tries, "try"), "on any of "+strs.Count(tries, "try"), "after "+strs.Count(tries, "try")
	if tries == 1 {
		every, some, after = "on its one try", "on its one try", "after one try"
	}
	var lead string
	switch {
	case first:
		lead = label + " is limiting requests right now."
	case limited:
		lead = label + " limited every one of " + strs.Count(tries, "try") + "."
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
		next = "Its limit resets at " + clock(resets, now) + ", in " + wait(left) + ". Send /retry after that, or pick another model with /model."
	}
	text := lead + " " + next
	if alone {
		text += " Add a fallback model in /settings and it takes over next time."
	}
	switch said = strings.TrimSpace(said); {
	case said != "":
		text += "\n\n" + label + " said: " + strs.Sentence(said)
	case failure != nil && failure.Own:
		// The failure's words are icebath's own account of what went wrong, never the provider's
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

// Refused returns the words of a request the provider refused in a way no retry gets past: for a refused credential by how the account
// signs in, auth being oauth for a sign-in and api_key for a key, otherwise by the reason, with what to do and then what the provider
// said. A sign-in that can't be renewed any more is told with its own remedy. suggestion is the model name with the vendor prefix it may
// lack, empty when there is none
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
			strs.Filled(strs.Full(signIn.Message), "This sign-in can't be renewed any more. Connect the provider another way in /providers.")
	case reason == provider.ReasonAuth, reason == provider.ReasonAuthPermanent:
		if auth == string(provider.AuthOAuth) {
			body = label + " did not accept your sign-in, so the model can't be reached. " + credentials.Relogin(label)
		} else {
			body = label + " did not accept your API key, so the model can't be reached. Change the key in /providers."
		}
	default:
		body = label + " refused the request, and retrying won't help. Pick another model with /model, or see the details in /logs."
		if words, ok := refusals[reason]; ok {
			body = words(label, model)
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

// The sentence that says when the limit a request was refused for lifts, as the provider named it with the failure, empty for a refusal of
// any other reason or with no reset named (upstream _stamp_limit_reset)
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

// The words of each reason a request is refused for that no retry gets past, by the provider's label and the model
var refusals = map[provider.Reason]func(label, model string) string{
	provider.ReasonReasoningConfig: func(label, model string) string {
		return label + " refused the reasoning effort set for " + model + ". Pick an effort it offers with /reasoning, or change the effort " +
			"of the task that made the request in /settings."
	},
	provider.ReasonModelNotFound: func(label, model string) string {
		return label + " does not have the model " + model + ". Pick another model with /model."
	},
	provider.ReasonFormat: func(label, model string) string {
		return label + " refused this request as malformed, so the model did not answer. Start a new session with /new, or pick another " +
			"model with /model. If it keeps happening, run /doctor."
	},
	provider.ReasonRoleAlternation: func(label, model string) string {
		return label + " needs your messages and the model's to take strict turns, and it refused the shape of this session. Start a new " +
			"session with /new, or pick another model with /model."
	},
	provider.ReasonCertificate: func(label, model string) string {
		return "icebath could not verify the security certificate of " + label + ", so the connection was refused. A company proxy or an " +
			"outdated certificate store on this computer is the usual cause. See the details in /logs, or pick another provider with /model."
	},
	provider.ReasonPolicyBlocked: func(label, model string) string {
		return label + " refused this request because of a policy on your account, such as its data or privacy settings or a block the " +
			"model's upstream provider placed on the account, so the model did not answer and retrying won't help. Check the account with " +
			"the provider, or pick another model with /model."
	},
	provider.ReasonDataPolicy: func(label, model string) string {
		return "This session holds content that may only go to models within its data use limits, and " + model + " on " + label +
			" is not one of them, so nothing was sent. Pick another model with /model, or start a new session with /new. Sending it again " +
			"here is refused the same way."
	},
	provider.ReasonUpstreamBlocked: func(label, model string) string {
		return "A firewall or proxy in front of " + label + " blocked the request before it reached the model, so your key is probably " +
			"fine. Set a custom User-Agent with /settings extra headers, check the proxy or firewall rules, or pick another provider with " +
			"/model."
	},
	provider.ReasonRegionBlocked: func(label, model string) string {
		return label + " does not serve requests from the region this one came from, so " + model + " can't be reached from here. Your " +
			"key is fine. Pick a provider that serves your region with /model."
	},
	provider.ReasonGuardrail: func(label, model string) string {
		return label + "'s prompt injection guard refused this request before it reached any model, so the key is fine. The guard reads " +
			"the whole request, tool output included, and retrying won't help. Change the guard or allow the phrase it matched in the " +
			"provider account's settings. The patterns it matched are in the provider's words below."
	},
	provider.ReasonBilling: func(label, model string) string {
		return label + " says the account is out of credit or usage for " + model + ", so retrying won't help until it has room again. " +
			"Add credit with the provider, or pick another model with /model."
	},
	provider.ReasonEntitlement: func(label, model string) string {
		return label + " does not let this account use " + model + ". Pick another model with /model, or use an account that may in " +
			"/providers."
	},
	provider.ReasonImageTooLarge: func(label, model string) string {
		return "The request was still over the size limit of " + label + " after its images were shrunk. Send smaller images, or pick " +
			"another model with /model."
	},
	provider.ReasonImageCorrupt: func(label, model string) string {
		return label + " could not read an image of the request. Send the image again in another format, or pick another model with " +
			"/model."
	},
}

// Filtered returns the words of a request the provider's safety filter refused, with what to do and then what the provider said
func Filtered(label, said string) string {
	label = cmp.Or(strings.TrimSpace(label), "The provider")
	text := label + "'s safety filter refused this request, so the model did not answer. Rewording it, removing any sensitive attachments, " +
		"or picking another model with /model can help."
	if said = strings.TrimSpace(said); said != "" {
		text += "\n\n" + label + " said: " + strs.Sentence(said)
	}
	return text
}

// Fields fill the words of Site: the model and the provider's label, the details of the failure, how many tries it took, the step limit,
// and for a server that refused a request as too large, the tokens the session uses and the context window icebath expects
type Fields struct {
	Model, Label, Detail string
	Tries, Limit         int
	Tokens, Window       int
}

// Site returns the words of a failure code or an outcome of the loop that has copy of its own, empty for a code with none. A field left
// empty takes its plain default
func Site(code Code, fields Fields) string {
	words, ok := sites[code]
	if !ok {
		return ""
	}
	fields.Model, fields.Label = cmp.Or(strings.TrimSpace(fields.Model), "the model"), cmp.Or(strings.TrimSpace(fields.Label), "The provider")
	text := words(fields)
	if detail := strings.TrimSpace(fields.Detail); detail != "" && detailed[code] {
		text += "\n\nDetails: " + detail
	}
	return text
}

// Codes whose words end with the details of the failure
var detailed = map[Code]bool{Invalid: true, Loop: true, LocalError: true, Host: true}

// The words of each code and outcome Site tells
var sites = map[Code]func(f Fields) string{
	Overflow: func(f Fields) string {
		return "This session has grown too long for " + f.Model + ", and icebath couldn't summarize enough of it. Start a new session with " +
			"/new, which keeps this one, or try /compress again.\nA model with a bigger context window also works."
	},
	TooLarge: func(f Fields) string {
		return "This session, including its attachments, is too large to send to " + f.Model + ", and icebath couldn't shrink it enough. " +
			"Start a new session with /new, which keeps this one, or try /compress again."
	},
	CompressionOff: func(f Fields) string {
		return "This session is too long for " + f.Model + ", and Shorten long sessions is off, which /settings shorten long sessions turns " +
			"on. Type /compress to summarize it now, /new to start a new session, or pick a model with a bigger context window."
	},
	ServerRejected: func(f Fields) string {
		return "The model server refused this request as too large, though the session only uses about " + strs.Thousands(f.Tokens) +
			" out of the " + strs.Thousands(f.Window) + " tokens that icebath expects " + f.Model + " to read, so summarizing would not " +
			"help. Another request on the same server may have been using its room, or the server runs " + f.Model + " with a smaller " +
			"context window.\nWait a moment and send /retry. If it keeps happening, check the context size set on the server."
	},
	Truncated: func(f Fields) string {
		return "The model's reply was cut off at its output limit before it finished, so icebath did not run the unfinished action. " +
			"Nothing changed. Send “continue”, ask for the work in smaller steps, or raise the model's output limit."
	},
	Unreported: func(f Fields) string {
		return "The model's action arrived cut off partway through, so icebath did not run it and nothing changed. The model did not " +
			"report reaching its output limit, so a dropped connection or a provider or proxy cutting the reply short is the likely cause. " +
			"Send /retry, and if it keeps happening, ask for the work in smaller steps."
	},
	DroppedCall: func(f Fields) string {
		return "The connection to " + f.Label + " kept dropping while the model wrote a large action, so nothing ran. Check your network " +
			"and send /retry. Asking for the file in smaller parts also helps."
	},
	ClosedCall: func(f Fields) string {
		return f.Label + " kept closing the stream before the model finished writing its action, without reporting an error, so nothing " +
			"ran. The provider or a proxy in front of it is likely cutting long replies short. Send /retry, or ask for the work in smaller " +
			"steps."
	},
	Invalid: func(f Fields) string {
		times := strs.Count(max(f.Tries, 1), "time")
		return f.Label + " sent back an empty or broken reply " + times + ", so it is probably overloaded or limiting requests. " + nextRetry
	},
	Loop: func(f Fields) string {
		return "icebath hit repeated errors and stopped this reply so it would not keep retrying. " + nextLoop
	},
	LocalError: func(f Fields) string {
		return "icebath hit an internal error while handling the model's reply and stopped this reply. " + nextLoop
	},
	Shutdown: func(f Fields) string {
		return "icebath was shutting down and stopped this reply. Your session is saved: open it again and send your message once more."
	},
	NoSummary: func(f Fields) string {
		return "I ran out of steps for this reply after " + strs.Count(max(f.Limit, 1), "model call") + " before finishing, and couldn't " +
			"write a summary. Send “continue” to keep going, or raise Max steps under Agent in /settings."
	},
	Busy: func(f Fields) string {
		return "This session is busy with another reply, so this message did not start. Send it again once that reply ends."
	},
	Backend: func(f Fields) string {
		return "The connection to icebath dropped while this reply ran. Your session is saved: connect again and send your message once " +
			"more."
	},
	Host: func(f Fields) string {
		return "icebath failed while running this reply. Send your message again, and if it keeps failing, run /doctor."
	},
	Persistence: func(f Fields) string {
		return "icebath couldn't save this session, so it stopped rather than lose your messages. Send your message again, and if it keeps " +
			"failing, run /doctor to check storage."
	},
}

// Resets returns when the provider says its limit lifts, as one sentence with the time and the wait left, the minutes rounded up. Empty
// once that time has passed
func Resets(at, now time.Time) string {
	if at.IsZero() || at.Sub(now) < time.Second {
		return ""
	}
	return "The limit resets at " + clock(at, now) + ", in " + wait(at.Sub(now)) + "."
}

// The time a limit lifts at, in local time: the clock alone today, the weekday within a week, the date otherwise
func clock(at, now time.Time) string {
	at = at.Local()
	now = now.In(at.Location())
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

// The wait left until a limit lifts, in hours and minutes with the minutes rounded up, at least one minute
func wait(left time.Duration) string {
	minutes := max((int(left/time.Second)+59)/60, 1)
	if hours := minutes / 60; hours > 0 {
		return fmt.Sprintf("%dh %02dm", hours, minutes%60)
	}
	return fmt.Sprintf("%dm", minutes)
}

// Label returns the status line of a request refused for the reason, false for a reason with none of its own, which the status names by
// the refusal's HTTP status
func Label(reason provider.Reason) (string, bool) {
	label, ok := labels[reason]
	return label, ok
}

// The status line of each reason a request is refused for that has one
var labels = map[provider.Reason]string{
	provider.ReasonReasoningConfig: "The provider refused the reasoning effort. Pick an effort it offers.",
	provider.ReasonContentPolicy:   "The provider's safety filter refused this request.",
	provider.ReasonUpstreamBlocked: "A firewall or proxy in front of the provider blocked this request.",
	provider.ReasonRegionBlocked: "The provider does not serve requests from your region for this model. The key was accepted: pick a " +
		"provider that serves your region with /model.",
	provider.ReasonGuardrail:     "The provider's prompt injection guard refused this request.",
	provider.ReasonCertificate:   "The provider's security certificate could not be verified.",
	provider.ReasonImageTooLarge: "The request was still over the provider's size limit after its images were shrunk.",
}

// What the provider said in a failure, its credential shapes masked and the HTTP status it starts with left off. Empty when it said
// nothing
func told(failure *provider.APIError) string {
	if failure == nil {
		return ""
	}
	return strings.TrimSpace(credentials.Masked(bare(failure)))
}

// A failure's message without the HTTP status it starts with
func bare(failure *provider.APIError) string {
	text := strings.TrimSpace(failure.Message)
	if failure.StatusCode > 0 {
		text = strings.TrimSpace(strings.TrimPrefix(text, fmt.Sprintf("HTTP %d:", failure.StatusCode)))
	}
	return text
}

// The reason of each failure kind, for a failure no classifier gave a reason
var kindReasons = map[provider.ErrorKind]provider.Reason{
	provider.ErrAuth: provider.ReasonAuth, provider.ErrRateLimit: provider.ReasonRateLimit, provider.ErrQuota: provider.ReasonBilling,
	provider.ErrContextOverflow: provider.ReasonContextOverflow, provider.ErrModelNotFound: provider.ReasonModelNotFound,
	provider.ErrServer: provider.ReasonServerError, provider.ErrNetwork: provider.ReasonTimeout,
	provider.ErrContentFilter: provider.ReasonContentPolicy, provider.ErrEmptyResponse: provider.ReasonEmpty,
	provider.ErrInvalidRequest: provider.ReasonFormat,
}

// ReasonOf returns the reason of a failure: the classifier's, otherwise the one its kind means, unknown for nil
func ReasonOf(failure *provider.APIError) provider.Reason {
	if failure == nil {
		return provider.ReasonUnknown
	}
	if failure.Reason != "" {
		return failure.Reason
	}
	if reason, ok := kindReasons[failure.Kind]; ok {
		return reason
	}
	return provider.ReasonUnknown
}

// Words of a connection a proxy, a CDN or the network cut mid reply
var droppingWords = regexp.MustCompile(`(?i)connection lost|connection reset|connection closed|network connection|network error|terminated`)

// Whether a failure is a stream a proxy or CDN cut mid reply, with no status
func dropping(failure *provider.APIError) bool {
	if failure.StatusCode != 0 {
		return false
	}
	text := failure.Message
	if failure.Err != nil {
		text += " " + failure.Err.Error()
	}
	return droppingWords.MatchString(text)
}
