package server

import (
	"context"
	"regexp"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// ReasonWords returns sentences in the caller's language for a reason that a bot message records. A known reason code gets its own
// words, an unknown code reads as words, and a reason already in words comes back as a sentence. It returns "" for an empty reason.
func ReasonWords(ctx context.Context, reason string) string {
	return reasoned(lang.Of(ctx), reason)
}

// codeShape matches a reason code: lowercase words joined by underscores.
var codeShape = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-z0-9]+(?:_[a-z0-9]+)*$`) })

// reasoned returns sentences in said's language for a reason that a bot message records. A known reason code gets its own words, an
// unknown code reads as words, and a reason already in words comes back as a full sentence. It returns "" for an empty reason.
func reasoned(said *lang.Language, reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return ""
	}
	if words := gloss(said, reason); words != "" {
		return words
	}
	if codeShape().MatchString(reason) {
		return strs.Full(strings.ReplaceAll(reason, "_", " "))
	}
	return strs.Full(reason)
}

// gloss returns the sentences in said's language for a reason code a bot message records, or "" for a code it does not know.
func gloss(said *lang.Language, code string) string {
	switch code {
	case "target_busy", "busy":
		return said.T("The bot stayed busy past the time a message may wait in its queue.")
	case "queued_expired":
		return said.T("The message expired before the bot could take it.")
	case "loop_guard":
		return said.T("The bot paused messages from other bots for a while to stop a loop.")
	case "not_sent":
		return said.T("The sender withdrew the message before it arrived.")
	case "no_bot":
		return said.T("The target profile is not a bot.")
	case "cut_off":
		return said.T("icebath stopped before the reply finished.")
	case "turn_deadline_exceeded":
		return said.T("The reply ran past its time limit.")
	case "stopped", "cancelled":
		return said.T("The message was stopped.")
	case "peer_unreachable":
		return said.T("The peer icebath could not be reached.")
	case "peer_refused":
		return said.T("The peer icebath refused the message.")
	case "suppressed":
		return said.T("The bot turned off failure reports, so the report was recorded without waking it.")
	case "runtime_offline":
		return said.T("The bot on the other connection is offline, so nothing was queued.")
	case "runtime_unavailable":
		return said.T("The other connection could not run the bot.")
	case "delivery_timeout":
		return said.T("The relaying client took the message and never reported how it ended.")
	case "unknown_outcome":
		return said.T("The bot may have acted on the message, so it must not be sent again.")
	case "unknown_profile":
		return said.T("The other connection has no profile with that name.")
	case "invalid_params":
		return said.T("The other connection refused the message as invalid.")
	case "unknown":
		return said.T("The message failed with an unclassified error.")
	case "auth":
		return said.T("The bot's provider did not accept its sign-in, or no provider is set up for its profile.")
	case "rate_limit":
		return said.T("The bot's provider is limiting requests right now.")
	case "quota":
		return said.T("The bot's provider account is out of credit or over its quota.")
	case "context_overflow":
		return said.T("The reply needed more context than the bot's model accepts.")
	case "invalid_request":
		return said.T("The bot's provider refused the request as invalid.")
	case "model_not_found":
		return said.T("The bot's model does not exist at its provider.")
	case "server":
		return said.T("The bot's provider had a server error.")
	case "network":
		return said.T("The bot's provider could not be reached over the network.")
	case "content_filter":
		return said.T("The bot's provider blocked the reply with its content filter.")
	case "empty_response":
		return said.T("The bot's model returned an empty reply.")
	}
	return ""
}
