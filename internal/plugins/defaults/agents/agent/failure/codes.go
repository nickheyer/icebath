// Package failure holds the words and the descriptor of a failed turn: the codes of failures no provider gave, the copy a failure is told
// in, the gloss of a reason, the fallback switch line, the explainers of a reply that ended with no answer, and the card a client draws
package failure

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Code is a turn failure that is no provider verdict, or an outcome of the loop that has copy of its own
type Code string

// Failure codes the turn's own sites give, beside the reasons of provider.Reason
const (
	Truncated   Code = "truncated"
	Invalid     Code = "invalid_response"
	Loop        Code = "loop_error"
	Shutdown    Code = "shutdown"
	Busy        Code = "session_busy"
	Backend     Code = "backend_connection"
	Host        Code = "host_error"
	Persistence Code = "session_persistence_failed"
)

// Outcomes of the loop that Site words and that are no failure code of their own: the failure they end with carries a reason or a code
// above
const (
	Overflow       Code = Code(provider.ReasonContextOverflow)
	TooLarge       Code = Code(provider.ReasonPayloadTooLarge)
	CompressionOff Code = "compression_disabled"
	ServerRejected Code = "server_context_rejection"
	Unreported     Code = "truncated_unreported"
	DroppedCall    Code = "stream_dropped_tool_call"
	ClosedCall     Code = "stream_closed_tool_call"
	LocalError     Code = "local_processing_error"
	NoSummary      Code = "max_iterations_no_summary"
)

// Why a turn ended where it ended, the word the turn keeps as its exit. A word that ends in a detail, such as max_iterations_reached(30/30),
// is read by its start
const (
	ExitEmpty              = "empty_response_exhausted"
	ExitRetries            = "all_retries_exhausted_no_response"
	ExitPartial            = "partial_stream_recovery"
	ExitPrior              = "fallback_prior_turn_content"
	ExitRedirects          = "redirect_restart_limit_exceeded"
	ExitRebuilt            = "rebuilt_restart_limit_exceeded"
	ExitBudget             = "budget_exhausted"
	ExitSmallWindow        = "runtime_context_too_small"
	ExitPending            = "pending_tool_result"
	ExitInterrupted        = "interrupted_during_api_call"
	ExitSteps              = "max_iterations_reached"
	ExitErrorNearSteps     = "error_near_max_iterations"
	ExitRepeated           = "repeated_outer_errors"
	ExitPersistence        = "session_persistence_failed"
	ExitLocal              = "local_processing_error"
	ExitCompressionTimeout = "context_compression_timeout"
	ExitCompressionSpent   = "context_compression_exhausted"
	ExitTruncated          = "length_truncated"
	ExitCallDropped        = "length_stream_dropped"
)

// Exit is the failure verdict of a turn's exit
type Exit struct {
	// A provider.Reason value or a Code
	Code      string
	Retryable bool
	// False for an advisory verdict: the code is told, and the turn keeps the failed and completed it ended with
	Fails bool
}

// The verdict of each exit that carries one, in the order its start is matched
var exits = []struct {
	prefix string
	exit   Exit
}{
	// The reasoning alone may be the answer, and a scheduled run stays silent on it
	{ExitEmpty, Exit{Code: string(provider.ReasonEmpty), Retryable: true}},
	{ExitRetries, Exit{Code: string(provider.ReasonServerError), Retryable: true, Fails: true}},
	// The loop stopped on a tool result with no text after it
	{ExitPending, Exit{Code: string(Loop), Retryable: true, Fails: true}},
	// A local fault that repeats on the same input is no failure of the task
	{ExitLocal, Exit{Code: string(Loop)}},
	{ExitRepeated, Exit{Code: string(Loop), Retryable: true, Fails: true}},
	{ExitErrorNearSteps, Exit{Code: string(Loop), Retryable: true, Fails: true}},
	{ExitCompressionTimeout, Exit{Code: string(provider.ReasonContextOverflow), Fails: true}},
	{ExitCompressionSpent, Exit{Code: string(provider.ReasonContextOverflow), Fails: true}},
	{ExitSmallWindow, Exit{Code: string(provider.ReasonContextOverflow), Fails: true}},
	{ExitPersistence, Exit{Code: string(Persistence), Retryable: true, Fails: true}},
	// The loop ends these unfinished rather than failed, with an explainer
	{ExitRedirects, Exit{Code: string(Loop), Retryable: true}},
	{ExitRebuilt, Exit{Code: string(Loop), Retryable: true}},
	// A reply cut at its output limit that could not be continued: the turn keeps what came, unfinished
	{ExitTruncated, Exit{Code: string(Truncated), Retryable: true}},
	{ExitCallDropped, Exit{Code: string(provider.ReasonTimeout), Retryable: true}},
}

// ExitOf returns the failure verdict of a turn's exit, false for an exit that carries none
func ExitOf(exit string) (Exit, bool) {
	for _, row := range exits {
		if strings.HasPrefix(exit, row.prefix) {
			return row.exit, true
		}
	}
	return Exit{}, false
}

// Exits a turn's end gives a failure the turn named no exit for, which say less of the failure than its error does
var errorExits = []string{ExitRetries, ExitLocal, ExitPersistence}

// Verdict returns the failure verdict of a turn's exit that stands over the card of the error the turn failed with, for every reader of a
// turn's end alike: the verdict of ExitOf, false for an exit that carries none and for one the turn's end gave a failure that named no exit
func Verdict(exit string) (Exit, bool) {
	for _, word := range errorExits {
		if strings.HasPrefix(exit, word) {
			return Exit{}, false
		}
	}
	return ExitOf(exit)
}
