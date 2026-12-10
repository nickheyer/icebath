package hooks

import (
	"cmp"
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Schema the records are written in, and its version
const (
	CompactionSchema  = "icebath.compaction"
	CompactionVersion = "1"
)

// Names of the marks: a committed rewrite of what the model sees next, and every other attempt
const (
	MarkCompaction = "compaction"
	MarkAttempt    = "compaction.attempt"
)

// Routes an attempt record names under route: the agent's own history, or a provider that keeps the conversation itself and compacts it
// there
const (
	RouteOwn  = "icebath"
	RouteHeld = "provider"
)

// The record of one attempt to rewrite a session's history, told as a mark: the session the record is of, the session the turn that made it
// started in (a compaction that went on in a new session moves the turn off it), the name of the mark and the flat v1 record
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

// Every key of a v1 record, so a reader sees one shape; a value not known is null
var compactionFields = []string{"harness", "kind", "scope", "official", "method", "trigger", "trigger_class", "overflow_reason", "outcome",
	"failure_class", "attempt_id", "session_id", "tokens_before", "tokens_after", "tokens_reclaimed", "token_count_method", "messages_before",
	"messages_after", "items_dropped", "context_limit", "threshold_tokens", "protected_head_tokens", "middle_window_tokens",
	"protected_tail_tokens", "duration_ms", "summary_generation_ms", "aux_call_duration_ms", "queue_wait_ms", "commit_ms", "summarizer_provider",
	"summarizer_model", "tool_results_pruned", "reasoning_items_pruned", "summary_input_omitted_chars", "compression_count", "in_place",
	"session_rotated", "split_status", "cache_break", "has_focus_topic"}

// Keys of a record that hold a whole number, a true or false, and a name of the summary model's that no set closes
var (
	compactionCounts = []string{"tokens_before", "tokens_after", "tokens_reclaimed", "messages_before", "messages_after", "items_dropped",
		"context_limit", "threshold_tokens", "protected_head_tokens", "middle_window_tokens", "protected_tail_tokens", "duration_ms",
		"summary_generation_ms", "aux_call_duration_ms", "queue_wait_ms", "commit_ms", "tool_results_pruned", "reasoning_items_pruned",
		"summary_input_omitted_chars", "compression_count"}
	compactionFlags = []string{"official", "in_place", "session_rotated", "cache_break", "has_focus_topic"}
	compactionNames = []string{"summarizer_provider", "summarizer_model"}
)

// Counts of an attempt record copied as they are, by the key of the attempt record and the key of the v1 record
var attemptCounts = map[string]string{"tokens_before": "tokens_before", "tokens_after": "tokens_after",
	"tokens_reclaimed": "tokens_reclaimed", "messages_before": "messages_before", "messages_after": "messages_after",
	"items_dropped": "items_dropped", "main_context_limit": "context_limit", "effective_threshold": "threshold_tokens",
	"protected_head_tokens": "protected_head_tokens", "middle_window_tokens": "middle_window_tokens",
	"protected_tail_tokens": "protected_tail_tokens", "total_duration_ms": "duration_ms", "summary_generation_ms": "summary_generation_ms",
	"aux_call_duration_ms": "aux_call_duration_ms", "queue_wait_ms": "queue_wait_ms", "commit_ms": "commit_ms",
	"tool_results_pruned": "tool_results_pruned", "reasoning_items_pruned": "reasoning_items_pruned",
	"summary_input_omitted_chars": "summary_input_omitted_chars"}

// The v1 closed sets: what a categorical field of a record may hold, any other value written as other
var (
	compactionKinds    = oneOf("summarize", "micro_summarize", "prune_tool_results", "provider_native")
	compactionScopes   = oneOf("history", "provider")
	compactionMethods  = oneOf("llm_summary", "aux_fallback_main", "deterministic_fallback", "deterministic_prune", "provider", "none")
	compactionTriggers = oneOf("manual", "turn_start_threshold", "pre_api", "post_tool", "idle", "engine_preflight", "overflow",
		"gateway_hygiene", "cache_expiry", "between_turns", "proactive_prune", "provider", "unknown")
	triggerClasses = oneOf("auto", "manual", "overflow", "provider", "unknown")
	// The reasons of a failed request whose recovery shrinks the request, and so compacts with the trigger overflow
	overflowReasons = oneOf("context_overflow", "payload_too_large", "long_context_tier")
	outcomes        = oneOf("committed", "aborted", "failed", "skipped", "blocked")
	splitStatuses   = oneOf("not_applicable", "in_place_committed", "rotated_committed", "failed_not_indexed", "aborted")
	countMethods    = oneOf("estimate_rough")
	// Attempts that ended before anything could fail: another path held the lock, nothing could be summarized, the user stopped it, or
	// a newer attempt took its place
	skipClasses = oneOf("attempt_superseded", "empty_post_handoff_window", "explicit_interrupt", "insufficient_messages",
		"lock_contended", "no_compressible_window", "snapshot_stale")
	// Why an attempt was skipped or failed: the skips, the failures of a summary, and the guards, the routes a provider compacts on, lease
	// races, an empty transcript and the outcomes of a micro pass
	failureClasses = oneOf("attempt_superseded", "empty_post_handoff_window", "explicit_interrupt", "insufficient_messages",
		"lock_contended", "no_compressible_window", "snapshot_stale", "aux_model_fallback", "commit_fence_cancelled", "empty_transcript",
		"exception", "feasibility_skip", "no_progress", "none", "other", "pool_saturated", "rollback", "session_split_failed",
		"stall_deterministic_fallback", "stall_interrupted", "summary_auth_failure", "summary_empty_content_failure",
		"summary_generation_aborted", "summary_generation_failed", "summary_network_failure", "summary_overload_degraded",
		"summary_overload_failure", "summary_truncated_failure", "unknown", "would_grow", "blocked:cooldown", "blocked:structural_backoff",
		"blocked:ineffective", "blocked:unknown", "provider_native_compaction", "provider_compaction_off", "provider_no_thread",
		"provider_compaction_failed", "session_ownership_lost", "session_ownership_unreadable", "cooldown_state_unreadable", "summary_model_benched", "summarize_failed",
		"exchange_skipped", "defrag_failed", "stale_generation", "watermark_unavailable")
	// An attempt the summary ran but chose not to commit; every other abort is a failure
	abortedClasses = oneOf("would_grow", "no_progress", "commit_fence_cancelled")
	commitModes    = oneOf("in_place_committed", "rotated_committed")
)

// What a micro pass ended with, as the outcome of its record. Any other end failed
var microOutcomes = map[string]string{"absorbed": "committed", "defrag": "committed", "stale_generation": "skipped",
	"watermark_unavailable": "skipped"}

// Class each trigger is of when none is given: manual, overflow and provider their own, an unknown trigger unknown, every other automatic
var triggerClassOf = map[string]string{"manual": "manual", "overflow": "overflow", "provider": "provider", "unknown": "unknown",
	"other": "unknown"}

func oneOf(values ...string) map[string]bool {
	out := make(map[string]bool, len(values))
	for _, value := range values {
		out[value] = true
	}
	return out
}

// A record in the v1 shape from the values given: every key of v1 present and no other, each category closed to its set, each count a
// whole number, a fresh attempt id when none is given, and for a rewrite of the history whether it broke the prompt cache when that is not
// given, which a committed one does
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
	record["kind"] = named(closed(values["kind"], compactionKinds, "other"))
	record["scope"] = named(closed(values["scope"], compactionScopes, "other"))
	record["method"] = cmp.Or(closed(values["method"], compactionMethods, "other"), "none")
	trigger := cmp.Or(closed(values["trigger"], compactionTriggers, "other"), "unknown")
	record["trigger"] = trigger
	record["trigger_class"] = cmp.Or(closed(values["trigger_class"], triggerClasses, ""), triggerClassOf[trigger], "auto")
	record["overflow_reason"] = named(closed(values["overflow_reason"], overflowReasons, "other"))
	outcome := cmp.Or(closed(values["outcome"], outcomes, "other"), "other")
	record["outcome"] = outcome
	record["failure_class"] = FailureClass(text(values["failure_class"]))
	record["token_count_method"] = named(closed(values["token_count_method"], countMethods, "other"))
	record["split_status"] = named(closed(values["split_status"], splitStatuses, "other"))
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

// The record of one attempt of the summary, from the attempt record its telemetry logs and the summaries the session took so far, below zero
// when that is not known. An attempt on a route whose provider keeps the conversation is a compaction of the provider's, which breaks no
// prompt cache of the agent's
func AttemptRecord(attempt map[string]any, count int) map[string]any {
	held := text(attempt["route"]) == RouteHeld
	failure := FailureClass(text(attempt["failure_class"]))
	split := closed(attempt["split_status"], splitStatuses, "other")
	values := make(map[string]any, len(compactionFields))
	for from, to := range attemptCounts {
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
	if commitModes[split] {
		values["in_place"], values["session_rotated"] = split == "in_place_committed", split == "rotated_committed"
	}
	values["has_focus_topic"] = attempt["has_focus_topic"]
	return CompactionRecord(values)
}

// Outcome of an attempt: committed once it rewrote what the model sees next, even when a later step failed, the status it was committed
// or refused with otherwise, and for an abort skipped, aborted or failed by its class
func attemptOutcome(status, failure string, rewritten bool) string {
	switch {
	case rewritten:
		return "committed"
	case status != "aborted" && outcomes[status]:
		return status
	case status != "aborted":
		return "other"
	case skipClasses[failure]:
		return "skipped"
	case abortedClasses[failure]:
		return "aborted"
	}
	return "failed"
}

// The record of one micro pass between turns, from the record the pass logs
func MicroRecord(record map[string]any) map[string]any {
	ended := text(record["outcome"])
	outcome := cmp.Or(microOutcomes[ended], "failed")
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

// The record of a committed prune of old tool results: no model call, as many messages after it as before, its tokens counted roughly
func PruneRecord(session string, before, after, messages, pruned int) map[string]any {
	return CompactionRecord(map[string]any{"kind": "prune_tool_results", "scope": "history", "official": false,
		"trigger": "proactive_prune", "outcome": "committed", "method": "deterministic_prune", "failure_class": "none", "session_id": session,
		"tokens_before": before, "tokens_after": after, "tokens_reclaimed": before - after, "token_count_method": "estimate_rough",
		"messages_before": messages, "messages_after": messages, "tool_results_pruned": pruned})
}

// The record of a compaction a provider ran on the conversation it keeps, which the agent only saw, with the summaries the session took
// so far, below zero when that is not known
func NativeRecord(session string, count int) map[string]any {
	values := map[string]any{"kind": "provider_native", "scope": "provider", "official": false, "trigger": "provider",
		"outcome": "committed", "method": "provider", "failure_class": "none", "session_id": session}
	if count >= 0 {
		values["compression_count"] = count
	}
	return CompactionRecord(values)
}

// Name of the mark a record is told as: compaction for a committed rewrite of the history or of the provider's conversation, which a
// reader takes as the history being new, compaction.attempt for every other
func MarkName(record map[string]any) string {
	if scope := record["scope"]; record["outcome"] == "committed" && (scope == "history" || scope == "provider") {
		return MarkCompaction
	}
	return MarkAttempt
}

// Class of a failure closed to its set: an exception or a rollback keeps only that word, as the type after it may be a plugin's, none
// for no class and other for one outside the set
func FailureClass(v string) string {
	if v == "" {
		return "none"
	}
	if prefix, _, ok := strings.Cut(v, ":"); ok && (prefix == "exception" || prefix == "rollback") {
		v = prefix
	}
	if failureClasses[v] {
		return v
	}
	return "other"
}

// From fills the post_compaction event of the session that holds the compacted history now with what a committed record says of the
// compaction, with the session the record is of as the old one when the two differ. An event that names no session takes the record's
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

// The value closed to its set: empty for no text, the text when the set holds it, the fallback otherwise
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

// The value's text, empty for any value that is no text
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

// Text as a record holds it, null for none
func named(v any) any {
	if s := text(v); s != "" {
		return s
	}
	return nil
}

// A true or false as a record holds it, null for any other value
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

// A whole number as a record holds it: a time as its milliseconds, a number with no fraction as itself, null for any other value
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

// A whole number of a record as an event holds it, nil for none
func counted(value any) *int {
	if n, ok := whole(value).(int); ok {
		return &n
	}
	return nil
}
