package runner

import (
	"cmp"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/memory"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// One call of the memory tool or skill_manage a review made, with its arguments
type call struct {
	name string
	args map[string]any
}

// What a review saved, read from the results of its memory and skill_manage calls: a short line of each change, or with verbose the text
// of each; none when notices are off or nothing was saved
func Saved(messages []*sessionsv1.Message, mode string) []string {
	if mode == memoryconfig.NoticesOff {
		return nil
	}
	verbose := mode == memoryconfig.NoticesVerbose
	calls := map[string]call{}
	for _, message := range messages {
		for _, tool := range message.GetToolCalls() {
			if tool.GetName() != "memory" && tool.GetName() != skills.ManageTool {
				continue
			}
			args := map[string]any{}
			_ = json.Unmarshal([]byte(tool.GetArguments()), &args)
			calls[tool.GetId()] = call{name: tool.GetName(), args: args}
		}
	}
	var lines []string
	for _, message := range messages {
		if message.GetRole() != sessionsv1.Role_ROLE_TOOL {
			continue
		}
		made, ok := calls[message.GetToolCallId()]
		if !ok {
			continue
		}
		var data map[string]any
		if json.Unmarshal([]byte(message.GetText()), &data) != nil || data["success"] != true {
			continue
		}
		lines = append(lines, savedLines(made, data, verbose)...)
	}
	return strs.Unique(lines)
}

// The note a review's lines make in the chat, empty for none
func SavedNote(lines []string, verbose bool) string {
	switch {
	case len(lines) == 0:
		return ""
	case verbose:
		return "Saved from this conversation:\n- " + strings.Join(lines, "\n- ")
	}
	return "Saved from this conversation: " + strs.And(lines) + "."
}

func savedLines(made call, data map[string]any, verbose bool) []string {
	if made.name == skills.ManageTool {
		return skillLines(made.args, data, verbose)
	}
	target, _ := made.args["target"].(string)
	label := memory.Title(target)
	// The files are named as the Memory screen names them
	if data["staged"] == true {
		return []string{"a change to " + label + " that waits for you on the Memory screen"}
	}
	if !verbose {
		return []string{label + " updated"}
	}
	ops, _ := made.args["operations"].([]any)
	var lines []string
	for _, raw := range ops {
		op, _ := raw.(map[string]any)
		action, _ := op["action"].(string)
		content, _ := op["content"].(string)
		old, _ := op["old_text"].(string)
		switch action {
		case memory.OpAdd:
			lines = append(lines, fmt.Sprintf("%s: added “%s”", label, strs.Clip(strs.Line(content), 120)))
		case memory.OpPatch:
			lines = append(lines, fmt.Sprintf("%s: “%s” is now “%s”", label, strs.Clip(strs.Line(old), 60), strs.Clip(strs.Line(content), 120)))
		case memory.OpRemove:
			lines = append(lines, fmt.Sprintf("%s: removed “%s”", label, strs.Clip(strs.Line(old), 60)))
		}
	}
	if len(lines) == 0 {
		return []string{label + " updated"}
	}
	return lines
}

// Lines of a call of skill_manage: one for each of its operations that went through, with verbose the text a patch put in place
func skillLines(args, data map[string]any, verbose bool) []string {
	ops, _ := args["operations"].([]any)
	results, batched := data["results"].([]any)
	if !batched {
		// A call answered with no list of results made one operation, a delete
		if len(ops) != 1 {
			return nil
		}
		results = []any{map[string]any{"success": true}}
	}
	var lines []string
	for i, raw := range results {
		result, _ := raw.(map[string]any)
		if result["success"] != true {
			continue
		}
		var op map[string]any
		if i < len(ops) {
			op, _ = ops[i].(map[string]any)
		}
		name := cmp.Or(field(result, "name"), field(op, "name"), field(args, "name"))
		action := cmp.Or(field(result, "action"), field(op, "action"))
		path := cmp.Or(field(result, "file_path"), field(op, "file_path"))
		if old, now := field(op, "old_string"), field(op, "new_string"); verbose && action == "patch" && (old != "" || now != "") {
			lines = append(lines, fmt.Sprintf("skill %s: “%s” is now “%s”", name, strs.Clip(strs.Line(old), 80), strs.Clip(strs.Line(now), 80)))
			continue
		}
		if line := skillLine(name, action, path); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// Text of a field of decoded arguments or results, empty when it is missing or not text
func field(values map[string]any, key string) string {
	text, _ := values[key].(string)
	return text
}

func skillLine(name, action, path string) string {
	wording, known := skills.Worded(action)
	if !known || name == "" {
		return ""
	}
	verb := wording.Done
	if path != "" {
		return fmt.Sprintf("skill %s: %s %s", name, path, verb)
	}
	return fmt.Sprintf("skill %s %s", name, verb)
}
