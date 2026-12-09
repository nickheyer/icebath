package sessions

import (
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
)

// columnEdit is one change that an event makes to the declared column order of a table. With add, the column goes right after the column
// that after names, or first when after is empty. Without add, the column leaves the declared order and stays in every store that holds it
type columnEdit struct {
	add           bool
	column, after string
}

// layoutEvent is one change to the columns of a table, with its edits made in order
type layoutEvent struct {
	// Number from 01, UTC time of the change written as 2006-01-02T15:04Z, and what changed, apart by spaces. layout_test.go checks that
	// the numbers run in order, so an event put between two others fails it
	label string
	edits []columnEdit
}

// layoutHistory is the column history of one table: the columns that a row's record holds, in the order the table was first declared
// with, and the events that changed that order, oldest first. A column generated as it is read holds nothing in the record, so it has no
// place in the history
type layoutHistory struct {
	base   []string
	events []layoutEvent
}

// schemaHistory keeps, for every table that the schema fragments declare, its column history by table name in lower case.
// sqlitex.Reconcile brings a store to a newer schema by adding the columns it lacks at the end of the table, in declared order, and it
// never drops a column. A store therefore keeps its columns in the order they were added, which differs from the declared order once a
// change declares a column between two others. SQLite never rewrites the rows a table holds when a column is added, so a row written
// while the table had k columns holds exactly the first k columns of that order. A row that a rescue reads from the raw pages carries no
// column names, and the rescue finds the order that wrote it by replaying this history.
//
// When layout_test.go fails, a schema fragment added, removed or moved a column. Append an event at the end of that table's events,
// numbered next, with the edits that make the change: a moved column is a removal and then an add. Never edit or reorder an earlier
// event, because real stores were shaped by it. A new table gets an entry with the columns it is declared with, and a table that the
// schema no longer declares leaves with its entry, because no rescue copies its rows. The history starts at the tables as this build
// declares them, with no events
var schemaHistory = map[string]layoutHistory{
	// The core tables of schema.go
	"state_meta":     {base: []string{"key", "value"}},
	"system_prompts": {base: []string{"hash", "prompt"}},
	"sessions": {base: []string{"id", "profile", "source", "surface", "owner", "owner_since", "runtime_revision", "runtime_generation",
		"created_by", "relation", "conversation_id", "subagent_id", "transcript_path", "account", "effort", "speed", "route_from", "user_id",
		"session_key", "chat_id", "chat_type", "thread_id", "display_name", "origin_json", "transport_profile", "model", "model_config",
		"system_prompt_hash", "tool_names", "tools_hash", "prompt_cache_clock", "parent_session_id", "fork_after_row_id", "project_id",
		"started_at", "ended_at", "end_reason", "expiry_finalized", "message_count", "tool_call_count", "api_call_count", "input_tokens",
		"output_tokens", "cache_read_tokens", "cache_write_tokens", "reasoning_tokens", "cwd", "git_branch", "git_repo_root",
		"git_metadata_generation", "billing_provider", "billing_base_url", "billing_mode", "estimated_cost_usd", "actual_cost_usd",
		"cost_status", "cost_source", "pricing_version", "title", "title_source", "last_activity_at", "last_activity_description",
		"last_activity_provenance", "handoff_state", "handoff_platform", "handoff_error", "handoff_claimer",
		"compression_failure_cooldown_until", "compression_failure_error", "compression_fallback_streak", "compression_ineffective_count",
		"compression_recovery_deadline", "compression_overload_streak", "compressions", "rewind_count", "archived", "auto_archived", "pinned",
		"hidden", "yolo", "last_read_at", "transcript_revision", "stored_messages"}},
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

	// The runtime authority tables of schema_authority.go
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

	// The coordination tables of schema_coordination.go
	"compression_locks":   {base: []string{"session_id", "holder", "acquired_at", "expires_at"}},
	"session_turn_leases": {base: []string{"conversation_id", "holder", "acquired_at", "expires_at"}},
	"async_delegations": {base: []string{"delegation_id", "profile", "origin_session", "origin_ui_session_id", "parent_session_id",
		"origin_session_id", "state", "dispatched_at", "completed_at", "updated_at", "event_json", "result_json", "task_json", "record_json",
		"delivery_state", "delivery_attempts", "delivered_at", "owner", "owner_execution_id", "delivery_claim", "delivery_claimed_at"}},
	"resumable_subagents": {base: []string{"subagent_id", "profile", "state", "pinned", "stop_cause", "owner", "record_json", "created_at",
		"updated_at", "expires_at"}},

	// The worker tables of schema_workers.go
	"worker_executions": {base: []string{"execution_id", "session_id", "kind", "owner_epoch", "generation", "status", "adoption_digest",
		"last_sequence"}},
	"worker_receipts": {base: []string{"execution_id", "sequence", "payload_digest", "result_json"}},

	// The chat app tables of schema_gateway.go
	"gateway_routing":       {base: []string{"scope", "session_key", "entry_json", "updated_at"}},
	"gateway_hygiene_state": {base: []string{"session_key", "failure_streak"}},
	"delivery_obligations": {base: []string{"obligation_id", "session_key", "platform", "chat_id", "thread_id", "content", "state",
		"attempts", "created_at", "updated_at", "owner", "last_error", "profile"}},
	"telegram_topic_modes": {base: []string{"profile", "chat_id", "user_id", "enabled", "activated_at", "updated_at", "topics_enabled",
		"users_create_topics", "checked_at", "intro_message_id", "pinned_message_id"}},
	"telegram_topic_bindings": {base: []string{"profile", "chat_id", "thread_id", "user_id", "session_key", "session_id", "managed_mode",
		"linked_at", "updated_at"}},

	// The reaction and generation tables of schema_display.go
	"message_reactions":        {base: []string{"seq", "message_id", "session_id", "author", "emoji", "at", "seen"}},
	"conversation_generations": {base: []string{"source", "session_key", "generation"}},
}

// declaredSnapshots returns every column order that the table was declared with, oldest first: its first order, then the order after
// each event. It returns an error for a table that has no history, or a history that can't be replayed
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

// declaredColumns returns the column order that the schema declares for the table, the last of its snapshots
func declaredColumns(table string) ([]string, error) {
	snapshots, err := declaredSnapshots(table)
	if err != nil {
		return nil, err
	}
	return snapshots[len(snapshots)-1], nil
}

// reachableLayouts returns every column order that a store of the table can hold, as layoutHistory.layouts gives them. It returns an
// error for a table that has no history, or a history that can't be replayed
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

// historyOf returns the column history of the table, matched by name without regard to case as SQLite matches table names
func historyOf(table string) (layoutHistory, error) {
	h, ok := schemaHistory[strings.ToLower(table)]
	if !ok {
		return layoutHistory{}, fmt.Errorf("The schema history has no table %s.", table)
	}
	return h, nil
}

// replayError is the error for a table whose history can't be replayed, with the reason
func replayError(table string, err error) error {
	return fmt.Errorf("The schema history of the table %s can't be replayed, because %w.", table, err)
}

// snapshots replays the history: the first column order, then the order after each event, oldest first. Every snapshot is a slice of its
// own
func (h layoutHistory) snapshots() ([][]string, error) {
	held := map[string]bool{}
	for _, column := range h.base {
		name := strings.ToLower(column)
		switch {
		case name == "":
			return nil, errors.New("the first column order has a column with no name")
		case held[name]:
			return nil, fmt.Errorf("the first column order names the column %s twice", column)
		}
		held[name] = true
	}
	columns := slices.Clone(h.base)
	out := [][]string{slices.Clone(columns)}
	for _, e := range h.events {
		next, err := applyEdits(columns, e.edits)
		if err != nil {
			return nil, fmt.Errorf("the event %q %w", e.label, err)
		}
		columns = next
		out = append(out, slices.Clone(columns))
	}
	return out, nil
}

// layouts returns every column order that a store of the table can hold, each once. A store made at any snapshot holds that snapshot's
// order, and each later snapshot that opens it adds the columns the store lacks at the end, in their declared order, so every order is a
// snapshot followed by the columns that some later snapshots added, in turn. A column that an event removed stays in the orders that hold
// it. The snapshots come first, oldest first, and an order that a later snapshot declares again counts from where it was first declared,
// because more snapshots follow that one. Then come the longer orders, those grown by one opening before those grown by two.
//
// accept, when given, is called for each new order with the position where it starts to differ from the order it grew from, 0 for a
// snapshot, and must not change the order. A false answer leaves that order out with every order that would grow from it. A long history
// gives a very large number of orders without accept, so a caller turns down each order that its rows contradict
func (h layoutHistory) layouts(accept func(layout []string, first int) bool) (iter.Seq[[]string], error) {
	snapshots, err := h.snapshots()
	if err != nil {
		return nil, err
	}
	return func(yield func([]string) bool) {
		// reached is an order with the snapshot whose opening gave it, since only later snapshots add to it
		type reached struct {
			layout []string
			at     int
		}
		// seen keeps the earliest snapshot that gave each order found so far, by layoutKey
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
				held := map[string]bool{}
				for _, column := range r.layout {
					held[strings.ToLower(column)] = true
				}
				for later := r.at + 1; later < len(snapshots); later++ {
					var added []string
					for _, column := range snapshots[later] {
						if !held[strings.ToLower(column)] {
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
					// An order found again from an earlier snapshot grows from there too, and it was given out the first time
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

// applyEdits returns the column order after the edits, made one after another, and leaves the given order unchanged. Columns match by
// name without regard to case, as SQLite matches them
func applyEdits(columns []string, edits []columnEdit) ([]string, error) {
	out := slices.Clone(columns)
	for _, e := range edits {
		if e.column == "" {
			return nil, errors.New("adds or removes a column with no name")
		}
		at := columnIndex(out, e.column)
		if !e.add {
			if at < 0 {
				return nil, fmt.Errorf("removes the column %s, which the table does not have", e.column)
			}
			out = slices.Delete(out, at, at+1)
			continue
		}
		if at >= 0 {
			return nil, fmt.Errorf("adds the column %s, which the table has already", e.column)
		}
		place := 0
		if e.after != "" {
			anchor := columnIndex(out, e.after)
			if anchor < 0 {
				return nil, fmt.Errorf("adds the column %s after %s, which the table does not have", e.column, e.after)
			}
			place = anchor + 1
		}
		out = slices.Insert(out, place, e.column)
	}
	return out, nil
}

// columnIndex returns the place of the column in the order, matched by name without regard to case, and -1 when the order lacks it
func columnIndex(columns []string, column string) int {
	return slices.IndexFunc(columns, func(c string) bool { return strings.EqualFold(c, column) })
}

// layoutKey returns the order as one map key, with its names in lower case, so two spellings of one order are one key
func layoutKey(layout []string) string {
	return strings.ToLower(strings.Join(layout, "\x00"))
}
