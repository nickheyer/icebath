// Package failure defines turn failure codes, user-facing error copy, exit explainers, failure surface metadata, and the words and
// remedies the server sends for a failed reply, a refused sign-in, an exhausted account and a failed subagent.
package failure

import (
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Code identifies an agent-loop failure or outcome that has dedicated error copy.
type Code string

// Failure codes produced directly by the agent loop alongside provider.Reason values.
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

// Loop outcomes mapped to copy by Site (they resolve to an error code or provider.Reason above).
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

// Turn exit reason prefixes recorded when a turn finishes (detailed variants append "(...)").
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

// Exit describes the failure verdict derived from a turn exit reason.
type Exit struct {
	// Code is a provider.Reason value or a failure.Code.
	Code      string
	Retryable bool
	// Fails reports whether the verdict marks the turn failed, while false preserves existing flags as advisory.
	Fails bool
}

// Verdict mappings matched by turn exit prefix in priority order.
var exits = []struct {
	prefix string
	exit   Exit
}{
	// Reasoning-only replies may suffice, and scheduled runs treat empty responses quietly.
	{ExitEmpty, Exit{Code: string(provider.ReasonEmpty), Retryable: true}},
	{ExitRetries, Exit{Code: string(provider.ReasonServerError), Retryable: true, Fails: true}},
	// Loop stopped on a pending tool result with no follow-up assistant text.
	{ExitPending, Exit{Code: string(Loop), Retryable: true, Fails: true}},
	// Repeated identical local faults are advisory rather than task failures.
	{ExitLocal, Exit{Code: string(Loop)}},
	{ExitRepeated, Exit{Code: string(Loop), Retryable: true, Fails: true}},
	{ExitErrorNearSteps, Exit{Code: string(Loop), Retryable: true, Fails: true}},
	{ExitCompressionTimeout, Exit{Code: string(provider.ReasonContextOverflow), Fails: true}},
	{ExitCompressionSpent, Exit{Code: string(provider.ReasonContextOverflow), Fails: true}},
	{ExitSmallWindow, Exit{Code: string(provider.ReasonContextOverflow), Fails: true}},
	{ExitPersistence, Exit{Code: string(Persistence), Retryable: true, Fails: true}},
	// Restart-limit exits finish as unfinished rather than failed, with an explainer.
	{ExitRedirects, Exit{Code: string(Loop), Retryable: true}},
	{ExitRebuilt, Exit{Code: string(Loop), Retryable: true}},
	// Uncontinued truncated or dropped-call replies finish as unfinished.
	{ExitTruncated, Exit{Code: string(Truncated), Retryable: true}},
	{ExitCallDropped, Exit{Code: string(provider.ReasonTimeout), Retryable: true}},
}

// ExitOf returns the failure verdict for a turn exit prefix, or false if none matches.
func ExitOf(exit string) (Exit, bool) {
	for _, row := range exits {
		if strings.HasPrefix(exit, row.prefix) {
			return row.exit, true
		}
	}
	return Exit{}, false
}

// Exits where the failure the underlying error gives is more specific than the exit-derived verdict.
var errorExits = []string{ExitRetries, ExitLocal, ExitPersistence}

// Verdict returns the exit-derived verdict when it takes the place of the failure the error gives, or false otherwise.
func Verdict(exit string) (Exit, bool) {
	for _, word := range errorExits {
		if strings.HasPrefix(exit, word) {
			return Exit{}, false
		}
	}
	return ExitOf(exit)
}
