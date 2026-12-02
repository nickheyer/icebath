package tools

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/memory"
)

const description = "Save lasting facts to memory, which every later session starts with. Memory goes into every turn, so keep entries " +
	"short and worth their place.\n\n" +
	"How: make every change to one store in one call, as a list of operations, each {action, content, old_text}. The batch applies " +
	"whole or not at all, and the character limit is checked on what it makes, so one call can remove or shorten stale entries and add a " +
	"new one even when the add alone would not fit. The answer says how full the store is. One call finishes the update, so don't repeat " +
	"it.\n\n" +
	"When: only for facts that hold in every session whatever the task: who the user is, lasting facts of the environment, conventions " +
	"with no task of their own. What you learn while doing a task (a procedure, a pitfall, the user's preferences for that kind of work) " +
	"belongs in the skill of that task through skill_manage, which loads only when it is needed.\n\n" +
	"When full: an add that does not fit is refused with the current entries. Send one batch that removes or shortens enough stale " +
	"entries and adds the new one.\n\n" +
	targets + "\n\n" +
	"Skip: what is trivial or obvious, what is easy to find again, raw data, the progress of a task, logs of finished work and to do " +
	"lists (session_search finds those). A procedure that can be reused belongs in a skill."

const targets = "Targets: 'user' is who the user is (name, role, preferences, style). 'memory' is your notes (the environment, conventions, " +
	"quirks of tools, lessons)."

// Target description and the targets text when only one store is on
var single = map[string][2]string{
	memory.Notes: {"The store that is on: 'memory', your notes.",
		"Target: only 'memory' is on, your notes (the environment, conventions, quirks of tools, lessons)."},
	memory.User: {"The store that is on: 'user', who the user is.",
		"Target: only 'user' is on, who the user is (name, role, preferences, style)."},
}

// Schema of the memory tool offering the targets
func schema(on []string) map[string]any {
	enum := make([]any, len(on))
	for i, target := range on {
		enum[i] = target
	}
	target := map[string]any{"type": "string", "enum": enum, "description": "Which store: 'memory' for your notes, 'user' for who the user is."}
	text := description
	if len(on) == 1 {
		target["description"] = single[on[0]][0]
		text = strings.ReplaceAll(text, targets, single[on[0]][1])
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
						"content": map[string]any{"type": "string", "description": "For 'add', the new entry. For 'patch', the text in " +
							"place of old_text, the rest of the entry kept."},
						"old_text": map[string]any{"type": "string", "description": "For 'patch' and 'remove', text of one entry: 'patch' " +
							"replaces exactly this span, which must be in the entry once, and 'remove' deletes the whole entry. Leave it out " +
							"for 'add'."},
					},
					"required":             []any{"action"},
					"additionalProperties": false,
				},
			},
		},
		"required": []any{"target", "operations"},
	}}
}
