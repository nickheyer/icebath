package tools

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/memory"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What a call of the memory tool answers, as the model reads it
type Reply map[string]any

// Whether the call did what it was asked
func (r Reply) OK() bool {
	ok, _ := r["success"].(bool)
	return ok
}

func (r Reply) JSON() string {
	return tools.JSON(map[string]any(r))
}

func refused(message string) Reply {
	return Reply{"success": false, "error": message}
}

// How full the target is, as the model reads it
func usage(used, limit int) string {
	return fmt.Sprintf("%d%%, %s of %s characters", min(100, used*100/max(limit, 1)), strs.Thousands(used), strs.Thousands(limit))
}

// The reply of a write that went: what it did and how full the file is now
func success(target string, result memory.Result) Reply {
	reply := Reply{"success": true, "target": target, "usage": usage(result.Used, result.Limit),
		"message": "Saved. The write is complete, so do not repeat it."}
	if result.Duplicate {
		reply["message"] = "That entry is already there, so nothing changed."
	}
	if len(result.Added) > 0 {
		reply["added"] = result.Added
	}
	if len(result.Patches) > 0 {
		patched := make([]map[string]string, len(result.Patches))
		for i, patch := range result.Patches {
			patched[i] = map[string]string{"before": patch.Before, "after": patch.After}
		}
		reply["patched"] = patched
	}
	if len(result.Removed) > 0 {
		reply["removed"] = result.Removed
	}
	return reply
}

// The reply of a write the store refused: why, in words that tell the model what to do, with the entries it needs to do it
func explain(store *memory.Store, target string, result memory.Result) Reply {
	file := filepath.Base(store.Path(target))
	op := ""
	if result.At > 0 {
		op = fmt.Sprintf("Operation %d (%s): ", result.At, result.Action)
	}
	var message string
	reply := Reply{"success": false}
	switch result.Problem {
	case memory.Unreadable:
		message = file + " is there but could not be read, so nothing was written: writing it now could lose what it holds. Try again in a " +
			"moment."
	case memory.Invalid:
		message = op + invalid(result)
	case memory.Flagged:
		message = op + "the text matches " + result.Detail + ", a pattern of text that could steer the agent. The notes go into every prompt, " +
			"so it was not saved."
	case memory.Full:
		over := result.Used - result.Limit
		message = fmt.Sprintf("That would put %s at %s of %s characters. In one call, remove or shorten stale entries of current_entries to free "+
			"at least %s characters and make the new change. The limit is checked on what the whole batch makes.", file,
			strs.Thousands(result.Used), strs.Thousands(result.Limit), strs.Thousands(over))
		reply["current_entries"] = result.Entries
	case memory.NoMatch:
		message = op + "no entry holds '" + result.Old + "'. Copy old_text exactly from one entry."
		if strings.Contains(result.Old, "§") {
			message += " '§' separates entries, so old_text comes from one entry, with an operation for each."
		}
		if len(result.Closest) > 0 {
			reply["closest_entries"] = result.Closest
		} else {
			reply["current_entries"] = result.Entries
		}
	case memory.Ambiguous:
		message = op + "'" + result.Old + "' is in several entries. Give more of the text, so it names one."
		reply["matches"] = result.Matches
	case memory.Repeated:
		message = fmt.Sprintf("%s'%s' is %d times in the entry, and a patch changes one span. Give more of the text around it.", op, result.Old,
			result.Count)
	case memory.Unchanged:
		message = op + "the patch leaves the entry as it was."
	case memory.Stale:
		message = op + "the entry it was picked against changed since. Look at current_entries and try again."
		reply["current_entries"] = result.Entries
	case memory.Emptying:
		message = "That batch would remove every entry of " + file + ". Keep at least one by merging entries that overlap. To delete the last " +
			"entry on purpose, remove it alone."
	}
	reply["error"] = message + " Nothing was written."
	reply["usage"] = usage(result.Used, result.Limit)
	return reply
}

// What the person is shown of a change of the store in place of the reply to the model, under the line naming the store: each change it
// made, or why it made none
func told(result memory.Result) string {
	quote := func(text string, n int) string {
		return "“" + strs.Clip(strs.Line(text), n) + "”"
	}
	if !result.OK() {
		var why string
		switch result.Problem {
		case memory.Unreadable:
			why = "the file could not be read."
		case memory.Flagged:
			why = "the text looks like it could steer the agent."
		case memory.Full:
			why = "it would hold " + strs.Thousands(result.Used) + " of " + strs.Thousands(result.Limit) + " characters, so the agent makes room first."
		case memory.Emptying:
			why = "it would empty the file."
		case memory.Stale:
			why = "the entry it changes is no longer as it was."
		case memory.Invalid:
			why = "the change was incomplete."
		default:
			why = "the entry it changes was not found as written."
		}
		return "Not saved, as " + why
	}
	if result.Duplicate {
		return "Already there."
	}
	var lines []string
	for _, added := range result.Added {
		lines = append(lines, "Added "+quote(added, 200))
	}
	for _, patch := range result.Patches {
		lines = append(lines, quote(patch.Before, 100)+" is now "+quote(patch.After, 200))
	}
	for _, removed := range result.Removed {
		lines = append(lines, "Removed "+quote(removed, 100))
	}
	if len(lines) == 0 {
		return "Saved."
	}
	return strings.Join(lines, "\n")
}

// What an invalid op lacks
func invalid(result memory.Result) string {
	switch result.Detail {
	case "operations":
		return "operations is required: a list of {action, content, old_text} changes, with one item for a single change."
	case "action":
		return "the action must be add, patch or remove."
	case "old_text":
		return "old_text, the text of one entry it changes, is required."
	}
	if result.Action == memory.OpPatch {
		return "content, the new text in place of old_text, is required. To drop text inside an entry, patch a longer span that holds it. " +
			"'remove' deletes the whole entry."
	}
	return "content, the text of the new entry, is required."
}
