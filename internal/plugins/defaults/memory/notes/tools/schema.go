package tools

import (
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/memory"
)

const description = "Save lasting facts to memory, included at the start of every later session. Memory is included in every turn, so keep " +
	"entries short and worth their place.\n\n" +
	"How: make every change to one store in a single call as a list of operations, each {action, content, old_text}. The batch applies " +
	"atomically, and the character limit is checked after all operations apply, so one call can remove or shorten stale entries while " +
	"adding a new one even when the addition alone would not fit. The response reports remaining capacity. One call completes the update, " +
	"so do not repeat it.\n\n" +
	"When: only for facts that hold across every session regardless of task: user identity, lasting environment facts, and general " +
	"conventions. Task-specific lessons (procedures, pitfalls, task preferences) belong in the relevant skill via skill_manage, which " +
	"loads only when needed.\n\n" +
	"When full: an addition that exceeds the limit is rejected along with current_entries. Send one batch that removes or shortens enough " +
	"stale entries alongside the new one.\n\n" +
	targets + "\n\n" +
	"Skip: trivial or obvious facts, easily re-discovered details, raw data, task progress, completed work logs, and to-do lists " +
	"(session_search finds those). Reusable procedures belong in a skill."

const targets = "Targets: 'user' is who the user is (name, role, preferences, style). 'memory' is your notes (environment, conventions, " +
	"tool quirks, lessons)."

// Target description and help text when only one store is enabled, built on first use.
var single = sync.OnceValue(func() map[string][2]string {
	return map[string][2]string{
		memory.Notes: {"Target store: 'memory' (your notes).",
			"Target: only 'memory' is enabled (your notes: environment, conventions, tool quirks, lessons)."},
		memory.User: {"Target store: 'user' (user profile).",
			"Target: only 'user' is enabled (user profile: name, role, preferences, style)."},
	}
})

// returns is the JSON Schema for a memory tool result, built on first use.
var returns = sync.OnceValue(func() map[string]any {
	field := func(kind, description string) map[string]any {
		return map[string]any{"type": kind, "description": description}
	}
	entries := func(description string) map[string]any {
		return map[string]any{"type": "array", "description": description, "items": field("string", "One entry.")}
	}
	return map[string]any{"type": "object", "properties": map[string]any{
		"success": field("boolean", "True when the change was saved or staged for approval."),
		"target":  field("string", "The store the change went to: 'memory' or 'user'."),
		"usage":   field("string", "How full the store is, as a percentage and characters, worded for the model."),
		"used":    field("integer", "Characters the store holds after the change, or would hold when the change did not fit."),
		"limit":   field("integer", "Characters the store may hold."),
		"message": field("string", "What happened, for the model."),
		"added":   entries("Entries the change added."),
		"removed": entries("Entries the change removed."),
		"patched": map[string]any{"type": "array", "description": "Entries the change rewrote.", "items": map[string]any{
			"type": "object", "properties": map[string]any{
				"before": field("string", "The entry before the change."),
				"after":  field("string", "The entry after the change."),
			}}},
		"staged":          field("boolean", "True when the change waits for approval in /memory pending."),
		"pending_id":      field("string", "The waiting change's ID, for /memory approve and /memory reject."),
		"error":           field("string", "Why nothing was written."),
		"done":            field("boolean", "True when the model is told to stop calling the tool this turn."),
		"current_entries": entries("The entries the store holds, sent when the change needs them to be fixed."),
		"closest_entries": entries("Entries closest to an old_text that matched none."),
		"matches":         entries("Entries an old_text matched more than once."),
	}}
})

// schema builds the memory tool JSON schema for the enabled targets.
func schema(on []string) map[string]any {
	enum := make([]any, len(on))
	for i, target := range on {
		enum[i] = target
	}
	target := map[string]any{"type": "string", "enum": enum, "description": "Which store: 'memory' for your notes, 'user' for who the user is."}
	text := description
	if len(on) == 1 {
		only := single()[on[0]]
		target["description"] = only[0]
		text = strings.ReplaceAll(text, targets, only[1])
	}
	return map[string]any{"name": Name, "description": text, "parameters": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"target": target,
			"operations": map[string]any{
				"type":        "array",
				"description": "Changes applied together in one call against the final limit. A single change is a list of one.",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"action": map[string]any{"type": "string", "enum": []any{memory.OpAdd, memory.OpPatch, memory.OpRemove}},
						"content": map[string]any{"type": "string", "description": "For 'add', the new entry. For 'patch', the replacement for " +
							"old_text, preserving the rest of the entry."},
						"old_text": map[string]any{"type": "string", "description": "For 'patch' and 'remove', text from one entry: 'patch' " +
							"replaces this exact unique span, and 'remove' deletes the entire entry. Omit for 'add'."},
					},
					"required":             []any{"action"},
					"additionalProperties": false,
				},
			},
		},
		"required": []any{"target", "operations"},
	}}
}
