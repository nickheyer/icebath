package tools

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/memory"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Reply is a JSON response returned by the memory tool.
type Reply map[string]any

// OK reports whether the tool call succeeded.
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

// usage formats the store's character capacity usage.
func usage(used, limit int) string {
	return fmt.Sprintf("%d%%, %s of %s characters", min(100, used*100/max(limit, 1)), strs.Thousands(used), strs.Thousands(limit))
}

// success builds a Reply for a completed memory write.
func success(target string, result memory.Result) Reply {
	reply := Reply{"success": true, "target": target, "usage": usage(result.Used, result.Limit), "used": result.Used, "limit": result.Limit,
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

// explain builds a detailed error Reply telling the model how to fix a rejected write.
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
		message = file + " exists but could not be read, so nothing was written to avoid losing its contents. Try again in a moment."
	case memory.Invalid:
		message = op + invalid(result)
	case memory.Flagged:
		message = op + prompt.Refusal([]string{result.Detail}) + " Notes are included in every prompt."
	case memory.Full:
		over := result.Used - result.Limit
		message = fmt.Sprintf("That would put %s at %s of %s characters. In a single call, remove or shorten stale entries from "+
			"current_entries to free at least %s characters alongside your change. The limit is checked after the full batch.", file,
			strs.Thousands(result.Used), strs.Thousands(result.Limit), strs.Thousands(over))
		reply["current_entries"] = result.Entries
	case memory.NoMatch:
		message = op + "no entry contains '" + result.Old + "'. Copy old_text verbatim from a single entry."
		if strings.Contains(result.Old, "§") {
			message += " '§' separates entries; old_text must come from a single entry, using separate operations for each."
		}
		if len(result.Closest) > 0 {
			reply["closest_entries"] = result.Closest
		} else {
			reply["current_entries"] = result.Entries
		}
	case memory.Ambiguous:
		message = op + "'" + result.Old + "' matches multiple entries. Include more surrounding text to make it unique."
		reply["matches"] = result.Matches
	case memory.Repeated:
		message = fmt.Sprintf("%s'%s' appears %d times in the entry, and a patch requires a unique match. Include more surrounding text.", op,
			result.Old, result.Count)
	case memory.Unchanged:
		message = op + "the patch does not change the entry."
	case memory.Stale:
		message = op + "the target entry changed since it was read. Check current_entries and retry."
		reply["current_entries"] = result.Entries
	case memory.Emptying:
		message = "This batch would remove every entry in " + file + ". Keep at least one by merging overlapping entries, or remove the " +
			"last entry alone to delete it intentionally."
	}
	reply["error"] = message + " Nothing was written."
	reply["usage"] = usage(result.Used, result.Limit)
	reply["used"], reply["limit"] = result.Used, result.Limit
	return reply
}

// told formats a user-facing summary of a memory write result.
func told(result memory.Result) string {
	quote := func(text string) string {
		return "“" + strs.Line(text) + "”"
	}
	if !result.OK() {
		return result.Shown()
	}
	if result.Duplicate {
		return "Already there."
	}
	var lines []string
	for _, added := range result.Added {
		lines = append(lines, "Added "+quote(added))
	}
	for _, patch := range result.Patches {
		lines = append(lines, "Replaced "+quote(patch.Before)+" with "+quote(patch.After))
	}
	for _, removed := range result.Removed {
		lines = append(lines, "Removed "+quote(removed))
	}
	if len(lines) == 0 {
		return "Saved."
	}
	return strings.Join(lines, "\n")
}

// invalid describes the missing or invalid field in an operation.
func invalid(result memory.Result) string {
	switch result.Detail {
	case "operations":
		return "operations is required: a list of {action, content, old_text} operations."
	case "action":
		return "action must be add, patch, or remove."
	case "old_text":
		return "old_text is required and must match the entry being modified."
	}
	if result.Action == memory.OpPatch {
		return "content is required as the replacement for old_text. To delete text inside an entry, patch a longer span; use 'remove' to " +
			"delete an entire entry."
	}
	return "content is required for the new entry."
}
