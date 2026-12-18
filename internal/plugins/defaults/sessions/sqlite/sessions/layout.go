package sessions

import (
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"sync"
)

// columnEdit describes a single change to a table's declared column order. When add is true, the column is inserted after after, or first
// when after is empty. When add is false, the column leaves the declared order but stays in existing stores.
type columnEdit struct {
	add           bool
	column, after string
}

// layoutEvent represents a chronological change to a table's columns.
type layoutEvent struct {
	// Sequential label ("01 2006-01-02T15:04Z <summary>"). layout_test.go enforces monotonic numbering.
	label string
	edits []columnEdit
}

// layoutHistory records a table's initial stored columns and subsequent column-order events (oldest first), excluding generated columns.
type layoutHistory struct {
	base   []string
	events []layoutEvent
}

// schemaHistory returns the map from each lowercase table name to its column history.
// sqlitex.Reconcile appends missing columns to existing tables in declared order without dropping old columns, so upgraded stores retain
// historical column positions while SQLite leaves old row records unmodified until written again. Rescue scans replay this history to map
// raw-page records back to column names.
//
// Append a sequentially numbered event when a schema fragment adds, removes, or moves columns; never edit or reorder existing events.
var schemaHistory = sync.OnceValue(func() map[string]layoutHistory {
	return map[string]layoutHistory{
		// Core tables (schema.go)
		"state_meta":     {base: []string{"key", "value"}},
		"system_prompts": {base: []string{"hash", "prompt"}},
		"sessions": {base: []string{"id", "profile", "source", "surface", "owner", "owner_since", "abandoned_by", "runtime_revision",
			"runtime_generation", "created_by", "relation", "conversation_id", "subagent_id", "transcript_path", "account", "effort", "speed", "route_from", "user_id",
			"session_key", "chat_id", "chat_type", "thread_id", "display_name", "origin_json", "transport_profile", "model", "model_config",
			"system_prompt_hash", "tool_names", "tools_hash", "prompt_cache_clock", "parent_session_id", "fork_after_row_id", "project_id",
			"started_at", "ended_at", "end_reason", "expiry_finalized", "message_count", "tool_call_count", "api_call_count", "input_tokens",
			"output_tokens", "cache_read_tokens", "cache_write_tokens", "reasoning_tokens", "cwd", "git_branch", "git_repo_root",
			"git_metadata_generation", "billing_provider", "billing_base_url", "billing_mode", "estimated_cost_usd", "actual_cost_usd",
			"cost_status", "cost_source", "pricing_version", "title", "title_source", "last_activity_at", "last_activity_description",
			"last_activity_provenance", "handoff_state", "handoff_platform", "handoff_error", "handoff_claimer",
			"compression_failure_cooldown_until", "compression_failure_error", "compression_fallback_streak", "compression_ineffective_count",
			"compression_recovery_deadline", "compression_overload_streak", "compressions", "rewind_count", "archived", "auto_archived", "pinned",
			"hidden", "approval_mode", "last_read_at", "transcript_revision", "stored_messages"}},
		"messages": {base: []string{"id", "session_id", "role", "content", "tool_calls", "tool_call_id", "tool_name", "effect_disposition",
			"timestamp", "token_count", "finish_reason", "reasoning", "failed", "payload", "active", "compacted", "summary", "api_content",
			"display_kind", "display_slot", "display_metadata", "model_only", "message_uid", "absorbed_message_uids", "tool_call_uids",
			"tool_call_uid", "platform_message_id", "observed", "admission", "once_key"}},
		"session_model_usage": {base: []string{"session_id", "model", "billing_provider", "billing_base_url", "billing_mode", "task",
			"api_call_count", "input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "reasoning_tokens", "estimated_cost_usd",
			"actual_cost_usd", "cost_status", "cost_source", "unpriced_calls", "included_calls", "first_seen", "last_seen"}},
		"session_delegations": {base: []string{"delegation_id", "session_id", "started_by", "completed_at", "failed", "record_json"}},
		"session_notes":       {base: []string{"seq", "session_id", "after_id", "text", "created_at"}},
		"changes":             {base: []string{"seq", "writer", "session_id", "at"}},

		// Runtime authority tables (schema_authority.go)
		"runtime_epochs": {base: []string{"epoch", "holder", "instance", "began_at", "retired_at"}},
		"admissions": {base: []string{"seq", "admission_id", "request_id", "principal_id", "session_id", "lineage_json", "payload_json",
			"payload_digest", "intent", "status", "outcome", "owner_epoch", "generation", "created_at", "started_at", "attempts", "result_json",
			"settled_at", "compacted"}},
		"retired_sessions": {base: []string{"session_id", "retired_at", "expires"}},
		"retired_admissions": {base: []string{"admission_id", "seq", "request_id", "principal_id", "session_id", "payload_digest", "intent",
			"outcome", "owner_epoch", "generation", "result_json", "retired_at"}},
		"retired_workers": {base: []string{"execution_id", "session_id", "kind", "owner_epoch", "generation", "last_sequence", "receipts_json",
			"retired_at"}},
		"session_receipts": {base: []string{"session_id", "profile", "principal_id", "request_id", "route", "target_id", "entry_json",
			"policy_json", "lineage_json", "created_at", "picks_json"}},
		"session_receipt_segments": {base: []string{"segment_id", "owner_id", "position"}},
		"history_controls":         {base: []string{"session_id", "binding"}},
		"api_bindings":             {base: []string{"session_id", "receipt_json"}},
		"api_conversations":        {base: []string{"declared_key", "session_id"}},
		"mutation_receipts":        {base: []string{"fingerprint", "session_id", "receipt_json", "created_at"}},
		"retired_media":            {base: []string{"key", "kind", "value_json"}},

		// Coordination tables (schema_coordination.go)
		"compression_locks":   {base: []string{"session_id", "holder", "acquired_at", "expires_at"}},
		"session_turn_leases": {base: []string{"conversation_id", "holder", "acquired_at", "expires_at"}},
		"async_delegations": {base: []string{"delegation_id", "profile", "origin_session", "origin_ui_session_id", "parent_session_id",
			"origin_session_id", "state", "dispatched_at", "completed_at", "updated_at", "event_json", "result_json", "task_json", "record_json",
			"delivery_state", "delivery_attempts", "delivered_at", "owner", "owner_execution_id", "delivery_claim", "delivery_claimed_at"}},
		"resumable_subagents": {base: []string{"subagent_id", "profile", "state", "pinned", "stop_cause", "owner", "record_json", "created_at",
			"updated_at", "expires_at"}},

		// Worker tables (schema_workers.go)
		"worker_executions": {base: []string{"execution_id", "session_id", "kind", "owner_epoch", "generation", "status", "adoption_digest",
			"last_sequence"}},
		"worker_receipts": {base: []string{"execution_id", "sequence", "payload_digest", "result_json"}},

		// Gateway and chat tables (schema_gateway.go)
		"gateway_routing":       {base: []string{"scope", "session_key", "entry_json", "updated_at"}},
		"gateway_hygiene_state": {base: []string{"session_key", "failure_streak"}},
		"delivery_obligations": {base: []string{"obligation_id", "session_key", "platform", "chat_id", "thread_id", "content", "state",
			"attempts", "created_at", "updated_at", "owner", "last_error", "profile"}},
		"telegram_topic_modes": {base: []string{"profile", "chat_id", "user_id", "enabled", "activated_at", "updated_at", "topics_enabled",
			"users_create_topics", "checked_at", "intro_message_id", "pinned_message_id"}},
		"telegram_topic_bindings": {base: []string{"profile", "chat_id", "thread_id", "user_id", "session_key", "session_id", "managed_mode",
			"linked_at", "updated_at"}},

		// Reaction and generation tables (schema_display.go)
		"message_reactions":        {base: []string{"seq", "message_id", "session_id", "author", "emoji", "at", "seen"}},
		"conversation_generations": {base: []string{"source", "session_key", "generation"}},
	}
})

// declaredSnapshots returns every declared column order for the table, oldest first.
func declaredSnapshots(table string) ([][]string, error) {
	h, err := historyOf(table)
	if err != nil {
		return nil, err
	}
	snapshots, err := h.snapshots()
	if err != nil {
		return nil, replayError(table, err)
	}
	return snapshots, nil
}

// declaredColumns returns the current declared column order for the table.
func declaredColumns(table string) ([]string, error) {
	snapshots, err := declaredSnapshots(table)
	if err != nil {
		return nil, err
	}
	return snapshots[len(snapshots)-1], nil
}

// reachableLayouts yields every column order a store for table can have, filtered optionally by accept.
func reachableLayouts(table string, accept func(layout []string, first int) bool) (iter.Seq[[]string], error) {
	h, err := historyOf(table)
	if err != nil {
		return nil, err
	}
	layouts, err := h.layouts(accept)
	if err != nil {
		return nil, replayError(table, err)
	}
	return layouts, nil
}

// historyOf looks up the column history for table, matching SQLite's case-insensitive table names.
func historyOf(table string) (layoutHistory, error) {
	h, ok := schemaHistory()[strings.ToLower(table)]
	if !ok {
		return layoutHistory{}, fmt.Errorf("unknown table %s in schema history", table)
	}
	return h, nil
}

func replayError(table string, err error) error {
	return fmt.Errorf("cannot replay schema history for table %s: %w", table, err)
}

// snapshots returns the initial column order followed by the order after each event, using independent slices.
func (h layoutHistory) snapshots() ([][]string, error) {
	seenCols := map[string]bool{}
	for _, column := range h.base {
		name := strings.ToLower(column)
		switch {
		case name == "":
			return nil, errors.New("base columns include an empty column name")
		case seenCols[name]:
			return nil, fmt.Errorf("base columns duplicate %s", column)
		}
		seenCols[name] = true
	}
	columns := slices.Clone(h.base)
	out := [][]string{slices.Clone(columns)}
	for _, e := range h.events {
		next, err := applyEdits(columns, e.edits)
		if err != nil {
			return nil, fmt.Errorf("event %q: %w", e.label, err)
		}
		columns = next
		out = append(out, slices.Clone(columns))
	}
	return out, nil
}

// layouts yields each unique column order reachable via snapshot upgrades in breadth-first order. When accept is non-nil, it receives each
// candidate order and the starting index of newly appended columns (0 for snapshots); returning false prunes that branch.
func (h layoutHistory) layouts(accept func(layout []string, first int) bool) (iter.Seq[[]string], error) {
	snapshots, err := h.snapshots()
	if err != nil {
		return nil, err
	}
	return func(yield func([]string) bool) {
		// reached pairs an order with the snapshot index that produced it so only later snapshots extend it.
		type reached struct {
			layout []string
			at     int
		}
		// seen maps layoutKey to the earliest snapshot index that reached that order.
		seen := map[string]int{}
		var frontier []reached
		for i, snapshot := range snapshots {
			key := layoutKey(snapshot)
			if _, ok := seen[key]; ok {
				continue
			}
			if accept != nil && !accept(slices.Clone(snapshot), 0) {
				continue
			}
			seen[key] = i
			frontier = append(frontier, reached{layout: snapshot, at: i})
			if !yield(slices.Clone(snapshot)) {
				return
			}
		}
		for len(frontier) > 0 {
			var next []reached
			for _, r := range frontier {
				present := map[string]bool{}
				for _, column := range r.layout {
					present[strings.ToLower(column)] = true
				}
				for later := r.at + 1; later < len(snapshots); later++ {
					var added []string
					for _, column := range snapshots[later] {
						if !present[strings.ToLower(column)] {
							added = append(added, column)
						}
					}
					if len(added) == 0 {
						continue
					}
					candidate := slices.Concat(r.layout, added)
					key := layoutKey(candidate)
					at, found := seen[key]
					if found && at <= later {
						continue
					}
					if accept != nil && !accept(slices.Clone(candidate), len(r.layout)) {
						continue
					}
					// Record the updated snapshot index without re-emitting an already yielded order.
					seen[key] = later
					next = append(next, reached{layout: candidate, at: later})
					if !found && !yield(slices.Clone(candidate)) {
						return
					}
				}
			}
			frontier = next
		}
	}, nil
}

// applyEdits returns the updated column order after applying edits sequentially, matching column names case-insensitively.
func applyEdits(columns []string, edits []columnEdit) ([]string, error) {
	out := slices.Clone(columns)
	for _, e := range edits {
		if e.column == "" {
			return nil, errors.New("edit specifies an empty column name")
		}
		at := columnIndex(out, e.column)
		if !e.add {
			if at < 0 {
				return nil, fmt.Errorf("removes missing column %s", e.column)
			}
			out = slices.Delete(out, at, at+1)
			continue
		}
		if at >= 0 {
			return nil, fmt.Errorf("adds existing column %s", e.column)
		}
		place := 0
		if e.after != "" {
			anchor := columnIndex(out, e.after)
			if anchor < 0 {
				return nil, fmt.Errorf("adds column %s after missing column %s", e.column, e.after)
			}
			place = anchor + 1
		}
		out = slices.Insert(out, place, e.column)
	}
	return out, nil
}

// columnIndex returns the index of column in columns (case-insensitive), or -1 if missing.
func columnIndex(columns []string, column string) int {
	return slices.IndexFunc(columns, func(c string) bool { return strings.EqualFold(c, column) })
}

// layoutKey returns a case-normalized map key for a column layout.
func layoutKey(layout []string) string {
	return strings.ToLower(strings.Join(layout, "\x00"))
}
