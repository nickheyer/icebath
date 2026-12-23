package hooks

import (
	"cmp"
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Schema name and version for compaction records.
const (
	CompactionSchema  = "icebath.compaction"
	CompactionVersion = "1"
)

// Mark names for committed history rewrites vs. other compaction attempts.
const (
	MarkCompaction = "compaction"
	MarkAttempt    = "compaction.attempt"
)

// Compaction route identifiers for local history vs. provider-managed conversations.
const (
	RouteOwn  = "icebath"
	RouteHeld = "provider"
)

// CompactionMark represents a compaction attempt or committed rewrite record for a session.
type CompactionMark struct {
	Session string         `json:"session_id"`
	Turn    string         `json:"turn_session_id"`
	Name    string         `json:"name"`
	Record  map[string]any `json:"record"`
}

func (CompactionMark) Point() string { return CompactionMarked }

func (c CompactionMark) call() string {
	id, _ := c.Record["attempt_id"].(string)
	return cmp.Or(id, c.Session)
}

// Canonical v1 compaction record keys. Unknown values default to nil.
var compactionFields = []string{"harness", "kind", "scope", "official", "method", "trigger", "trigger_class", "overflow_reason", "outcome",
	"failure_class", "attempt_id", "session_id", "tokens_before", "tokens_after", "tokens_reclaimed", "token_count_method", "messages_before",
	"messages_after", "items_dropped", "context_limit", "threshold_tokens", "protected_head_tokens", "middle_window_tokens",
	"protected_tail_tokens", "duration_ms", "summary_generation_ms", "aux_call_duration_ms", "queue_wait_ms", "commit_ms", "summarizer_provider",
	"summarizer_model", "tool_results_pruned", "reasoning_items_pruned", "summary_input_omitted_chars", "compression_count", "in_place",
	"session_rotated", "split_status", "cache_break", "has_focus_topic"}

// Field groups normalized as integers, booleans, and open-ended model/provider strings.
var (
	compactionCounts = []string{"tokens_before", "tokens_after", "tokens_reclaimed", "messages_before", "messages_after", "items_dropped",
		"context_limit", "threshold_tokens", "protected_head_tokens", "middle_window_tokens", "protected_tail_tokens", "duration_ms",
		"summary_generation_ms", "aux_call_duration_ms", "queue_wait_ms", "commit_ms", "tool_results_pruned", "reasoning_items_pruned",
		"summary_input_omitted_chars", "compression_count"}
	compactionFlags = []string{"official", "in_place", "session_rotated", "cache_break", "has_focus_topic"}
	compactionNames = []string{"summarizer_provider", "summarizer_model"}
)

// Maps source attempt record integer fields to canonical v1 record keys.
var attemptCounts = sync.OnceValue(func() map[string]string {
	return map[string]string{"tokens_before": "tokens_before", "tokens_after": "tokens_after",
		"tokens_reclaimed": "tokens_reclaimed", "messages_before": "messages_before", "messages_after": "messages_after",
		"items_dropped": "items_dropped", "main_context_limit": "context_limit", "effective_threshold": "threshold_tokens",
		"protected_head_tokens": "protected_head_tokens", "middle_window_tokens": "middle_window_tokens",
		"protected_tail_tokens": "protected_tail_tokens", "total_duration_ms": "duration_ms", "summary_generation_ms": "summary_generation_ms",
		"aux_call_duration_ms": "aux_call_duration_ms", "queue_wait_ms": "queue_wait_ms", "commit_ms": "commit_ms",
		"tool_results_pruned": "tool_results_pruned", "reasoning_items_pruned": "reasoning_items_pruned",
		"summary_input_omitted_chars": "summary_input_omitted_chars"}
})

// Closed enum sets for v1 categorical fields. Unrecognized values map to "other".
var (
	compactionKinds    = oneOf("summarize", "micro_summarize", "prune_tool_results", "provider_native")
	compactionScopes   = oneOf("history", "provider")
	compactionMethods  = oneOf("llm_summary", "aux_fallback_main", "deterministic_fallback", "deterministic_prune", "provider", "none")
	compactionTriggers = oneOf("manual", "turn_start_threshold", "pre_api", "post_tool", "idle", "engine_preflight", "overflow",
		"gateway_hygiene", "cache_expiry", "between_turns", "proactive_prune", "provider", "unknown")
	triggerClasses = oneOf("auto", "manual", "overflow", "provider", "unknown")
	// Request failure reasons that trigger overflow recovery compaction.
	overflowReasons = oneOf("context_overflow", "payload_too_large", "long_context_tier")
	outcomes        = oneOf("committed", "aborted", "failed", "skipped", "blocked")
	splitStatuses   = oneOf("not_applicable", "in_place_committed", "rotated_committed", "failed_not_indexed", "aborted")
	countMethods    = oneOf("estimate_rough")
	// Failure classes representing early skips before summary generation ran.
	skipClasses = oneOf("attempt_superseded", "empty_post_handoff_window", "explicit_interrupt", "insufficient_messages",
		"lock_contended", "no_compressible_window", "snapshot_stale")
	// Allowed failure_class values across skips, summary errors, guards, provider routes, and micro-compaction.
	failureClasses = oneOf("attempt_superseded", "empty_post_handoff_window", "explicit_interrupt", "insufficient_messages",
		"lock_contended", "no_compressible_window", "snapshot_stale", "aux_model_fallback", "commit_fence_cancelled", "empty_transcript",
		"exception", "feasibility_skip", "no_progress", "none", "other", "pool_saturated", "rollback", "session_split_failed",
		"stall_deterministic_fallback", "stall_interrupted", "summary_auth_failure", "summary_empty_content_failure",
		"summary_generation_aborted", "summary_generation_failed", "summary_network_failure", "summary_overload_degraded",
		"summary_overload_failure", "summary_truncated_failure", "unknown", "would_grow", "blocked:cooldown", "blocked:structural_backoff",
		"blocked:ineffective", "blocked:unknown", "provider_native_compaction", "provider_compaction_off", "provider_no_thread",
		"provider_compaction_failed", "session_ownership_lost", "session_ownership_unreadable", "cooldown_state_unreadable", "summary_model_benched", "summarize_failed",
		"exchange_skipped", "defrag_failed", "stale_generation", "watermark_unavailable")
	// Aborted attempts where summary generation ran but commit was declined.
	abortedClasses = oneOf("would_grow", "no_progress", "commit_fence_cancelled")
	commitModes    = oneOf("in_place_committed", "rotated_committed")
)

// Maps micro-compaction outcomes to canonical record outcomes. Unrecognized values map to "failed".
var microOutcomes = sync.OnceValue(func() map[string]string {
	return map[string]string{"absorbed": "committed", "defrag": "committed", "stale_generation": "skipped",
		"watermark_unavailable": "skipped"}
})

// Default trigger_class for each trigger when not explicitly set.
var triggerClassOf = sync.OnceValue(func() map[string]string {
	return map[string]string{"manual": "manual", "overflow": "overflow", "provider": "provider", "unknown": "unknown",
		"other": "unknown"}
})

// oneOf returns an accessor that builds the set of values on first use and returns the same set on every call.
func oneOf(values ...string) func() map[string]bool {
	return sync.OnceValue(func() map[string]bool {
		out := make(map[string]bool, len(values))
		for _, value := range values {
			out[value] = true
		}
		return out
	})
}

// CompactionRecord normalizes values into the canonical v1 compaction record shape.
func CompactionRecord(values map[string]any) map[string]any {
	record := make(map[string]any, len(compactionFields))
	for _, field := range compactionFields {
		record[field] = nil
	}
	for _, field := range compactionCounts {
		record[field] = whole(values[field])
	}
	for _, field := range compactionFlags {
		record[field] = flag(values[field])
	}
	for _, field := range compactionNames {
		record[field] = named(values[field])
	}
	record["harness"] = "icebath"
	record["kind"] = named(closed(values["kind"], compactionKinds(), "other"))
	record["scope"] = named(closed(values["scope"], compactionScopes(), "other"))
	record["method"] = cmp.Or(closed(values["method"], compactionMethods(), "other"), "none")
	trigger := cmp.Or(closed(values["trigger"], compactionTriggers(), "other"), "unknown")
	record["trigger"] = trigger
	record["trigger_class"] = cmp.Or(closed(values["trigger_class"], triggerClasses(), ""), triggerClassOf()[trigger], "auto")
	record["overflow_reason"] = named(closed(values["overflow_reason"], overflowReasons(), "other"))
	outcome := cmp.Or(closed(values["outcome"], outcomes(), "other"), "other")
	record["outcome"] = outcome
	record["failure_class"] = FailureClass(text(values["failure_class"]))
	record["token_count_method"] = named(closed(values["token_count_method"], countMethods(), "other"))
	record["split_status"] = named(closed(values["split_status"], splitStatuses(), "other"))
	record["attempt_id"] = text(values["attempt_id"])
	if record["attempt_id"] == "" {
		record["attempt_id"] = strs.Random(16)
	}
	record["session_id"] = text(values["session_id"])
	if record["cache_break"] == nil && record["scope"] == "history" {
		record["cache_break"] = outcome == "committed"
	}
	return record
}

// AttemptRecord converts an internal compaction telemetry record and prior compression count (or <0 if unknown) into a v1 record.
func AttemptRecord(attempt map[string]any, count int) map[string]any {
	held := text(attempt["route"]) == RouteHeld
	failure := FailureClass(text(attempt["failure_class"]))
	split := closed(attempt["split_status"], splitStatuses(), "other")
	values := make(map[string]any, len(compactionFields))
	for from, to := range attemptCounts() {
		values[to] = attempt[from]
	}
	values["kind"], values["scope"], values["official"] = "summarize", "history", true
	if held {
		values["kind"], values["scope"] = "provider_native", "provider"
	}
	values["method"] = attempt["method"]
	values["trigger"], values["trigger_class"] = "unknown", nil
	switch source := text(attempt["trigger_source"]); source {
	case "auto":
		values["trigger_class"] = "auto"
	case "":
	default:
		values["trigger"] = source
	}
	values["overflow_reason"] = attempt["overflow_reason"]
	rewritten, _ := flag(attempt["history_rewritten"]).(bool)
	values["outcome"] = attemptOutcome(text(attempt["commit_status"]), failure, rewritten)
	values["failure_class"] = failure
	values["attempt_id"] = attempt["attempt_id"]
	values["session_id"] = attempt["session_id"]
	values["token_count_method"] = attempt["token_count_method"]
	values["summarizer_provider"] = attempt["aux_provider"]
	values["summarizer_model"] = attempt["aux_model"]
	if count >= 0 {
		values["compression_count"] = count
	}
	values["split_status"] = split
	if commitModes()[split] {
		values["in_place"], values["session_rotated"] = split == "in_place_committed", split == "rotated_committed"
	}
	values["has_focus_topic"] = attempt["has_focus_topic"]
	return CompactionRecord(values)
}

// attemptOutcome derives the canonical outcome from commit status, failure class, and whether history was rewritten.
func attemptOutcome(status, failure string, rewritten bool) string {
	switch {
	case rewritten:
		return "committed"
	case status != "aborted" && outcomes()[status]:
		return status
	case status != "aborted":
		return "other"
	case skipClasses()[failure]:
		return "skipped"
	case abortedClasses()[failure]:
		return "aborted"
	}
	return "failed"
}

// MicroRecord builds a v1 compaction record from a between-turn micro-compaction telemetry entry.
func MicroRecord(record map[string]any) map[string]any {
	ended := text(record["outcome"])
	outcome := cmp.Or(microOutcomes()[ended], "failed")
	values := map[string]any{"kind": "micro_summarize", "scope": "history", "official": false, "trigger": "between_turns",
		"outcome": outcome, "method": "none", "failure_class": FailureClass(ended), "session_id": record["session_id"],
		"token_count_method": "estimate_rough", "messages_before": record["messages_before"], "messages_after": record["messages_after"],
		"duration_ms": record["duration_ms"], "threshold_tokens": record["threshold_tokens"], "context_limit": record["context_limit"],
		"summarizer_model": record["aux_model"]}
	if outcome == "committed" {
		values["method"], values["failure_class"] = "llm_summary", "none"
	}
	before, after := whole(record["tokens_before"]), whole(record["tokens_after"])
	values["tokens_before"], values["tokens_after"] = before, after
	if before != nil && after != nil {
		values["tokens_reclaimed"] = before.(int) - after.(int)
	}
	return CompactionRecord(values)
}

// PruneRecord builds a v1 compaction record for deterministic pruning of old tool results.
func PruneRecord(session string, before, after, messages, pruned int) map[string]any {
	return CompactionRecord(map[string]any{"kind": "prune_tool_results", "scope": "history", "official": false,
		"trigger": "proactive_prune", "outcome": "committed", "method": "deterministic_prune", "failure_class": "none", "session_id": session,
		"tokens_before": before, "tokens_after": after, "tokens_reclaimed": before - after, "token_count_method": "estimate_rough",
		"messages_before": messages, "messages_after": messages, "tool_results_pruned": pruned})
}

// NativeRecord builds a v1 compaction record for a provider-managed native compaction.
func NativeRecord(session string, count int) map[string]any {
	values := map[string]any{"kind": "provider_native", "scope": "provider", "official": false, "trigger": "provider",
		"outcome": "committed", "method": "provider", "failure_class": "none", "session_id": session}
	if count >= 0 {
		values["compression_count"] = count
	}
	return CompactionRecord(values)
}

// MarkName returns MarkCompaction for committed history or provider compactions, or MarkAttempt otherwise.
func MarkName(record map[string]any) string {
	if scope := record["scope"]; record["outcome"] == "committed" && (scope == "history" || scope == "provider") {
		return MarkCompaction
	}
	return MarkAttempt
}

// FailureClass normalizes v to a canonical failure_class, collapsing exception:* and rollback:* prefixes.
func FailureClass(v string) string {
	if v == "" {
		return "none"
	}
	if prefix, _, ok := strings.Cut(v, ":"); ok && (prefix == "exception" || prefix == "rollback") {
		v = prefix
	}
	if failureClasses()[v] {
		return v
	}
	return "other"
}

// From populates a Compacted post_compaction event from a committed compaction record.
func (c Compacted) From(record map[string]any) Compacted {
	session := text(record["session_id"])
	c.Session = cmp.Or(c.Session, session)
	c.Old = ""
	if session != c.Session {
		c.Old = session
	}
	c.Kind, c.Reason = text(record["kind"]), text(record["trigger"])
	c.Before, c.After = counted(record["tokens_before"]), counted(record["tokens_after"])
	c.Count, c.Removed = nil, nil
	if c.Kind == "summarize" {
		c.Count = counted(record["compression_count"])
	}
	if before, after := counted(record["messages_before"]), counted(record["messages_after"]); before != nil && after != nil {
		removed := *before - *after
		c.Removed = &removed
	}
	return c
}

// closed returns v if it is in set, empty if blank, or fallback otherwise.
func closed(value any, set map[string]bool, fallback string) string {
	v := text(value)
	switch {
	case v == "":
		return ""
	case set[v]:
		return v
	}
	return fallback
}

// text extracts a string from string or *string values.
func text(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case *string:
		if v != nil {
			return *v
		}
	}
	return ""
}

// named returns a non-empty string or nil.
func named(v any) any {
	if s := text(v); s != "" {
		return s
	}
	return nil
}

// flag returns a bool from bool or *bool values, or nil.
func flag(value any) any {
	switch v := value.(type) {
	case bool:
		return v
	case *bool:
		if v != nil {
			return *v
		}
	}
	return nil
}

// whole converts integer, duration (as milliseconds), or integral float/json.Number values to int, or nil.
func whole(value any) any {
	switch v := value.(type) {
	case nil, bool:
		return nil
	case time.Duration:
		return int(v.Milliseconds())
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n)
		}
		return nil
	}
	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return int(rv.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return int(rv.Uint())
	case reflect.Float32, reflect.Float64:
		if f := rv.Float(); f == math.Trunc(f) && !math.IsInf(f, 0) {
			return int(f)
		}
	case reflect.Pointer:
		if !rv.IsNil() {
			return whole(rv.Elem().Interface())
		}
	}
	return nil
}

// counted converts a record count value to *int, or nil.
func counted(value any) *int {
	if n, ok := whole(value).(int); ok {
		return &n
	}
	return nil
}
