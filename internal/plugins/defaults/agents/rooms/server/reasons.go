package server

import (
	"context"
	"regexp"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// ReasonWords returns sentences in the caller's language for a reason that a room records. A known reason code gets its own words, an
// unknown code reads as words, and a reason already in words comes back as a sentence. It returns "" for an empty reason.
func ReasonWords(ctx context.Context, reason string) string {
	return reasoned(lang.Of(ctx), reason)
}

// codeShape matches a reason code: lowercase words joined by underscores.
var codeShape = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-z0-9]+(?:_[a-z0-9]+)*$`) })

// reasoned returns sentences in said's language for a reason that a room records. A known reason code gets its own words, an unknown
// code reads as words, and a reason already in words comes back as a full sentence. It returns "" for an empty reason.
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

// gloss returns the sentences in said's language for a reason code a room records, or "" for a code it does not know.
func gloss(said *lang.Language, code string) string {
	switch code {
	case "auth":
		return said.T("The member's provider did not accept its sign-in, or no provider is set up for its profile.")
	case "rate_limit":
		return said.T("The member's provider is limiting requests right now.")
	case "quota":
		return said.T("The member's provider account is out of credit or over its quota.")
	case "context_overflow":
		return said.T("The reply needed more context than the member's model accepts.")
	case "invalid_request":
		return said.T("The member's provider refused the request as invalid.")
	case "model_not_found":
		return said.T("The member's model does not exist at its provider.")
	case "server":
		return said.T("The member's provider had a server error.")
	case "network":
		return said.T("The member's provider could not be reached over the network.")
	case "content_filter":
		return said.T("The member's provider blocked the reply with its content filter.")
	case "empty_response":
		return said.T("The member's model returned an empty reply.")
	case "turn_deadline_exceeded":
		return said.T("The reply ran past its time limit.")
	case "unknown":
		return said.T("The reply failed with an unclassified error.")
	case "stopped":
		return said.T("The reply was stopped.")
	case "superseded_by_newer_message":
		return said.T("A newer message in the same thread came first, so this reply stopped.")
	case "member_unavailable":
		return said.T("The member could not confirm how its reply ended.")
	case "member_unreachable":
		return said.T("The member's icebath could not be reached.")
	case "member_unseated":
		return said.T("The member's icebath refused to renew its seat in the room.")
	case "outcome_unknown":
		return said.T("It is not known whether the member replied.")
	case "run_cut_off":
		return said.T("icebath stopped during the reply several times in a row.")
	case "max_rounds":
		return said.T("The discussion reached its round limit.")
	case "max_messages":
		return said.T("The discussion reached its reply limit.")
	case "silent_round":
		return said.T("A whole round passed without a reply, so the discussion ended.")
	case "prepare_failed":
		return said.T("The room could not prepare member replies.")
	case "not_configured":
		return said.T("This icebath has no public address for other icebaths.")
	case "invalid_configuration":
		return said.T("Other icebaths cannot use the public address set here.")
	case "approvals_off":
		return said.T("The profile runs commands without approval, so rooms on other icebaths cannot seat it.")
	case "too_much_work":
		return said.T("The host had too much work for one report.")
	case "tasks_missing":
		return said.T("The report left out replies the host could not read.")
	case "unreadable_work":
		return said.T("The host reported work this icebath cannot read.")
	}
	return ""
}

// changeWords returns a phrase in said's language for a change kind that a room copy queues for its host. An unknown kind reads as
// words.
func changeWords(said *lang.Language, op string) string {
	switch op {
	case room.OpSend:
		return said.T("A message")
	case room.OpRename:
		return said.T("A rename")
	case room.OpStop:
		return said.T("A stop")
	case room.OpContinue:
		return said.T("Continuing the discussion")
	case room.OpApprove:
		return said.T("An approval answer")
	case room.OpRetry:
		return said.T("A retry")
	case room.OpDiscard:
		return said.T("A discarded reply")
	case room.OpDisband:
		return said.T("Disbanding the room")
	case room.OpFetch:
		return said.T("A file download")
	case room.OpConfigure:
		return said.T("A settings change")
	case room.OpMembers:
		return said.T("A member change")
	}
	return strs.Capital(strings.ReplaceAll(strings.TrimSpace(op), "_", " "))
}
