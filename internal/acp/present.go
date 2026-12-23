package acp

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/diff"
	"github.com/lotekrelay/icebath/v2/pkg/acp"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	toolsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Transcript display markers for hidden model-only messages and pre-hook withheld replies.
const (
	hidden   = "hidden"
	withheld = "withheld"
)

// iconKind maps a wire ToolIcon value and side-effect classification to an ACP tool call kind.
func iconKind(icon toolsv1.ToolIcon, effect tools.Effect) string {
	switch icon {
	case toolsv1.ToolIcon_TOOL_ICON_READ:
		return acp.KindRead
	case toolsv1.ToolIcon_TOOL_ICON_WRITE, toolsv1.ToolIcon_TOOL_ICON_EDIT:
		return acp.KindEdit
	case toolsv1.ToolIcon_TOOL_ICON_FIND, toolsv1.ToolIcon_TOOL_ICON_SEARCH:
		return acp.KindSearch
	case toolsv1.ToolIcon_TOOL_ICON_SHELL, toolsv1.ToolIcon_TOOL_ICON_OUTPUT, toolsv1.ToolIcon_TOOL_ICON_KILL, toolsv1.ToolIcon_TOOL_ICON_AGENT:
		return acp.KindExecute
	case toolsv1.ToolIcon_TOOL_ICON_FETCH:
		return acp.KindFetch
	case toolsv1.ToolIcon_TOOL_ICON_PLAN:
		return acp.KindThink
	case toolsv1.ToolIcon_TOOL_ICON_RECORD:
		if effect == tools.ReadOnly {
			return acp.KindRead
		}
		return acp.KindEdit
	case toolsv1.ToolIcon_TOOL_ICON_SERVER:
		if effect == tools.ReadOnly {
			return acp.KindRead
		}
		return acp.KindOther
	case toolsv1.ToolIcon_TOOL_ICON_ASK:
		return acp.KindOther
	}
	if effect == tools.ReadOnly {
		return acp.KindRead
	}
	return acp.KindOther
}

// kind returns the ACP tool call kind for a tool name.
func (a *ACP) kind(name string) string {
	def, ok := a.tools.Def(name)
	if !ok {
		return acp.KindOther
	}
	return iconKind(tools.IconProto(def.Icon), def.Effect)
}

// arguments parses raw JSON tool arguments into a map, returning an empty map on invalid or non-object input.
func arguments(raw string) map[string]any {
	held := map[string]any{}
	json.Unmarshal([]byte(raw), &held)
	if held == nil {
		held = map[string]any{}
	}
	return held
}

// written formats tool arguments as indented JSON.
func written(args map[string]any) string {
	var out strings.Builder
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	encoder.Encode(args)
	return out.String()
}

// brief formats a single argument value as a compact summary string.
func brief(value any) string {
	switch held := value.(type) {
	case nil:
		return ""
	case string:
		return strings.Join(strings.Fields(held), " ")
	case float64, bool:
		return fmt.Sprint(held)
	}
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

// title builds the display title for a tool call from its tool label and subject or first string argument.
func (a *ACP) title(call *sessionsv1.ToolCall, args map[string]any) string {
	def, declared := a.tools.Def(call.GetName())
	title := strs.Filled(def.Title, call.GetName())
	about := ""
	if declared && def.Subject != "" {
		about = brief(args[def.Subject])
	}
	if about == "" {
		// Decode raw JSON in order to preserve field order, which maps do not retain.
		decoder := json.NewDecoder(strings.NewReader(cmp.Or(call.GetShown(), call.GetArguments())))
		if token, err := decoder.Token(); err == nil && token == json.Delim('{') {
			for decoder.More() && about == "" {
				if _, err := decoder.Token(); err != nil {
					break
				}
				var value any
				if decoder.Decode(&value) != nil {
					break
				}
				if text, ok := value.(string); ok {
					about = brief(text)
				}
			}
		}
	}
	if about == "" {
		return title
	}
	return title + ": " + about
}

// placed resolves relative paths against cwd.
func placed(path, cwd string) string {
	if !filepath.IsAbs(path) && cwd != "" && !strings.HasPrefix(path, "~") {
		return filepath.Join(cwd, path)
	}
	return path
}

// locations returns file locations referenced by a tool call, excluding directories.
func (a *ACP) locations(cfg *config.Config, name string, args map[string]any, cwd string) []acp.ToolCallLocation {
	def, ok := a.tools.Def(name)
	if !ok || def.Paths == nil {
		return nil
	}
	paths, _ := def.Paths(&tools.Env{Cwd: cwd, Config: cfg}, args)
	var out []acp.ToolCallLocation
	for _, path := range paths {
		if path = strings.TrimSpace(path); path == "" {
			continue
		}
		path = placed(path, cwd)
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			continue
		}
		at := acp.ToolCallLocation{Path: path}
		if number, ok := args[def.Line].(float64); def.Line != "" && ok && number >= 1 {
			line := int(number)
			at.Line = &line
		}
		out = append(out, at)
	}
	return out
}

// started builds an in-progress ACP ToolCall payload.
func (a *ACP) started(cfg *config.Config, call *sessionsv1.ToolCall, cwd string, limit int) *acp.ToolCall {
	raw := arguments(call.GetArguments())
	args := arguments(cmp.Or(call.GetShown(), call.GetArguments()))
	out := &acp.ToolCall{ToolCallID: call.GetId(), Title: a.title(call, args), Kind: a.kind(call.GetName()), Status: acp.ToolInProgress,
		Locations: a.locations(cfg, call.GetName(), raw, cwd), RawInput: args}
	if len(args) > 0 {
		block := acp.TextBlock(clipped(written(args), limit))
		out.Content = []acp.ToolCallContent{{Content: &block}}
	}
	return out
}

// wholeLimit caps the file size read to produce full-file before/after diffs.
const wholeLimit = 4 << 20

// held reads a regular UTF-8 text file up to wholeLimit bytes.
func held(path string) (string, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > wholeLimit {
		return "", false
	}
	data, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(data) {
		return "", false
	}
	return strings.TrimPrefix(string(data), "\ufeff"), true
}

// changes parses a unified diff into editor diffs, using full file text when the local file matches unchanged.
func changes(text, cwd string) []acp.ToolCallContent {
	var out []acp.ToolCallContent
	for _, file := range diff.Parse(text) {
		path := file.Name()
		if path == "" || len(file.Hunks) == 0 {
			continue
		}
		path = placed(path, cwd)
		var before, after strings.Builder
		for _, hunk := range file.Hunks {
			took, put := hunk.Texts()
			before.WriteString(took)
			after.WriteString(put)
		}
		change := &acp.Diff{Path: path, NewText: after.String()}
		made, gone := file.From == "/dev/null", file.To == "/dev/null"
		if !made {
			old := before.String()
			change.OldText = &old
		}
		if now, there := held(path); there && !made && !gone {
			// Try both native and LF line endings when matching Windows files against the diff.
			for _, text := range []string{now, strings.ReplaceAll(now, "\r\n", "\n")} {
				if was, fits := diff.Apply(text, file.Hunks, true); fits {
					change.OldText, change.NewText = &was, text
					break
				}
			}
		}
		out = append(out, acp.ToolCallContent{Diff: change})
	}
	return out
}

// clipped trims whitespace and truncates text to limit runes if limit is positive.
func clipped(text string, limit int) string {
	text = strings.TrimSpace(text)
	if letters := []rune(text); limit > 0 && len(letters) > limit {
		text = string(letters[:limit]) + "\n... " + strs.Count(len(letters)-limit, "character") + " more"
	}
	return text
}

// outcome extracts human-readable result or error text from a tool message.
func outcome(result *sessionsv1.Message) string {
	if shown := strings.TrimSpace(result.GetShown()); shown != "" && !strings.HasPrefix(shown, "{") && !strings.HasPrefix(shown, "[") &&
		!strings.HasPrefix(shown, "data:") {
		return shown
	}
	var failure struct {
		Error string `json:"error"`
	}
	if result.GetFailed() && json.Unmarshal([]byte(result.GetText()), &failure) == nil && failure.Error != "" {
		return strs.Full(failure.Error)
	}
	return result.GetText()
}

// ended builds an ACP ToolCallUpdate for a completed or failed tool call.
func (a *ACP) ended(result *sessionsv1.Message, cwd string, limit int) *acp.ToolCallUpdate {
	update := &acp.ToolCallUpdate{ToolCallID: result.GetToolCallId(), Status: acp.ToolCompleted}
	if result.GetFailed() {
		update.Status = acp.ToolFailed
	}
	// Expose JSON object outputs as rawOutput for editor inspection.
	var object map[string]any
	if json.Unmarshal([]byte(result.GetText()), &object) == nil && object != nil {
		update.RawOutput = object
	}
	shown := strings.TrimSpace(result.GetShown())
	var made []acp.ToolCallContent
	if !result.GetFailed() {
		made = changes(shown, cwd)
	}
	switch kind, data, encoded := strings.Cut(strings.TrimPrefix(shown, "data:"), ";base64,"); {
	case len(made) > 0:
		update.Content = made
	case encoded && strings.HasPrefix(shown, "data:image/"):
		update.Content = []acp.ToolCallContent{{Content: &acp.ContentBlock{Image: &acp.MediaContent{Data: data, MimeType: kind}}}}
		if text := clipped(result.GetText(), limit); text != "" {
			block := acp.TextBlock(text)
			update.Content = append(update.Content, acp.ToolCallContent{Content: &block})
		}
	default:
		if text := clipped(outcome(result), limit); text != "" {
			block := acp.TextBlock(text)
			update.Content = []acp.ToolCallContent{{Content: &block}}
		}
	}
	return update
}

// planned extracts an ACP Plan from a tool result via registered Planner plugins, or returns nil.
func (a *ACP) planned(result *sessionsv1.Message) *acp.Plan {
	for _, registrant := range a.all() {
		planner, ok := registrant.(Planner)
		if !ok {
			continue
		}
		steps, told := planner.Plan(result)
		if !told {
			continue
		}
		out := &acp.Plan{Entries: []acp.PlanEntry{}}
		for _, step := range steps {
			text := strings.TrimSpace(step.Text)
			if text == "" {
				continue
			}
			status := acp.PlanPending
			switch {
			case step.Done:
				status = acp.PlanCompleted
			case step.Doing:
				status = acp.PlanInProgress
			}
			out.Entries = append(out.Entries, acp.PlanEntry{Content: text, Priority: acp.PriorityMedium, Status: status})
		}
		return out
	}
	return nil
}

// asked builds an ACP ToolCallUpdate card for an approval prompt.
func (a *ACP) asked(approval Approval) acp.ToolCallUpdate {
	out := acp.ToolCallUpdate{ToolCallID: "approval-" + approval.ID, Status: acp.ToolPending, Kind: acp.KindExecute,
		RawInput: map[string]any{"command": approval.Command, "description": approval.Reason}}
	title := strs.Filled(approval.Title, approval.Reason)
	if len(approval.Edits) > 0 {
		out.Kind = acp.KindEdit
		var paths []string
		for _, edit := range approval.Edits {
			change := &acp.Diff{Path: edit.Path, OldText: edit.Before}
			if edit.After != nil {
				change.NewText = *edit.After
			}
			out.Content = append(out.Content, acp.ToolCallContent{Diff: change})
			out.Locations = append(out.Locations, acp.ToolCallLocation{Path: edit.Path})
			paths = append(paths, edit.Path)
		}
		title = "Approve edit: " + strs.And(paths)
		out.RawInput = map[string]any{"paths": paths, "description": approval.Reason}
	} else {
		text := "$ " + approval.Command
		if approval.Reason != "" {
			text = approval.Reason + "\n" + text
		}
		block := acp.TextBlock(text)
		out.Content = []acp.ToolCallContent{{Content: &block}}
		if title == "" {
			title = approval.Command
		} else if approval.Command != "" && !strings.Contains(approval.Command, "\n") {
			title += ": " + approval.Command
		}
	}
	out.Title = &title
	return out
}

// replay converts stored transcript messages into ACP updates and returns IDs of open tool calls still running.
func (a *ACP) replay(cfg *config.Config, messages []*sessionsv1.Message, cwd string, limit int, running map[string]bool) ([]acp.SessionUpdate,
	[]string) {
	var out []acp.SessionUpdate
	var open, left []string
	chunk := func(message *sessionsv1.Message, text string) *acp.MessageChunk {
		return &acp.MessageChunk{Content: acp.TextBlock(text), MessageID: message.GetUid()}
	}
	for _, message := range messages {
		if message.GetRemoved() || message.GetModelOnly() {
			continue
		}
		switch message.GetRole() {
		case sessionsv1.Role_ROLE_USER:
			// Show the original user text for messages rewritten by a pre_llm_call hook.
			if text := a.tools.Show(cfg, message).GetText(); strings.TrimSpace(text) != "" && message.GetDisplay() != hidden {
				out = append(out, acp.SessionUpdate{UserMessage: chunk(message, text)})
				// Append any provider safety refusal notice after the user message.
				if notice := strings.TrimSpace(message.GetRefused()); notice != "" {
					out = append(out, acp.SessionUpdate{AgentMessage: &acp.MessageChunk{Content: acp.TextBlock(notice), MessageID: message.GetUid() + ":refused"}})
				}
			}
		case sessionsv1.Role_ROLE_ASSISTANT:
			if thought := strings.TrimSpace(message.GetReasoning()); thought != "" {
				out = append(out, acp.SessionUpdate{AgentThought: chunk(message, thought)})
			}
			if text := message.GetText(); strings.TrimSpace(text) != "" && message.GetDisplay() != withheld {
				out = append(out, acp.SessionUpdate{AgentMessage: chunk(message, text)})
			}
			// Redact hidden tool arguments when replaying stored assistant messages.
			for _, call := range a.tools.Show(cfg, message).GetToolCalls() {
				out = append(out, acp.SessionUpdate{ToolCall: a.started(cfg, call, cwd, limit)})
				open = append(open, call.GetId())
			}
		case sessionsv1.Role_ROLE_TOOL:
			out = append(out, acp.SessionUpdate{ToolCallUpdate: a.ended(message, cwd, limit)})
			open = slices.DeleteFunc(open, func(id string) bool { return id == message.GetToolCallId() })
			if told := a.planned(message); told != nil {
				out = append(out, acp.SessionUpdate{Plan: told})
			}
		}
	}
	for _, id := range open {
		if running[id] {
			left = append(left, id)
			continue
		}
		out = append(out, acp.SessionUpdate{ToolCallUpdate: &acp.ToolCallUpdate{ToolCallID: id, Status: acp.ToolFailed}})
	}
	return out, left
}
