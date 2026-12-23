package transport

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/diff"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Namespaced tool identifiers for Codex built-in steps recorded in session history.
const (
	ToolCommand = "codex_exec_command"
	ToolPatch   = "codex_apply_patch"
	ToolSearch  = "codex_web_search"
	ToolPlan    = "codex_update_plan"
	ToolView    = "codex_view_image"
	ToolDraw    = "codex_image_generation"
)

// Prefix applied to Codex MCP and subagent tool names in session history.
const ownPrefix = "codex_"

// Result words for a silent command, a declined command and a declined file change.
const (
	commandSilent  = "Command exited without output."
	commandRefused = "Command was declined by the user or an icebath rule."
	filesRefused   = "File changes were declined by the user or an icebath rule."
)

// Character limit for tool outputs and maximum byte size for attached images.
const (
	resultChars = 100_000
	pictureSize = 8 << 20
)

// Truncation marker appended when tool output exceeds resultChars.
const resultCut = "\n... [output cut at 100,000 characters]"

// capped truncates text to resultChars runes and appends resultCut when truncated.
func capped(text string) string {
	if utf8.RuneCountInString(text) <= resultChars {
		return text
	}
	return strs.Head(text, resultChars) + resultCut
}

// called converts a Codex thread item into a session ToolCall, returning false for non-tool items.
func called(item appserver.Item) (*sessionsv1.ToolCall, bool) {
	var name string
	var arguments any
	switch item.Type {
	case appserver.ItemCommand:
		name, arguments = ToolCommand, map[string]any{"command": item.Command, "cwd": item.Cwd}
	case appserver.ItemFileChange:
		changes := []map[string]string{}
		for _, change := range item.Changes {
			changes = append(changes, map[string]string{"path": change.Path, "kind": cmp.Or(change.Kind.Type, appserver.ChangeUpdate)})
		}
		changed := map[string]any{"changes": changes}
		// A change to one file puts its path at the top, so the call's subject is that file.
		if len(changes) == 1 {
			changed["path"] = changes[0]["path"]
		}
		name, arguments = ToolPatch, changed
	case appserver.ItemMCPToolCall:
		// Truncate tool names to 64 characters to satisfy model API limits.
		name = ownPrefix + "mcp__" + cmp.Or(item.Server, "mcp") + "__" + cmp.Or(item.Tool, "tool")
		name, arguments = strs.Head(toolName().ReplaceAllString(name, "_"), 64), object(item.Arguments)
	case appserver.ItemWebSearch:
		name, arguments = ToolSearch, map[string]any{"query": item.Query}
	case appserver.ItemImageView:
		name, arguments = ToolView, map[string]any{"path": item.Path}
	case appserver.ItemImageMade:
		name, arguments = ToolDraw, map[string]any{"prompt": item.RevisedPrompt}
	case appserver.ItemCollabAgent:
		name = strs.Head(toolName().ReplaceAllString(ownPrefix+snake(cmp.Or(item.Tool, "agent")), "_"), 64)
		arguments = map[string]any{"prompt": item.Prompt, "model": item.Model}
	default:
		return nil, false
	}
	encoded, err := json.Marshal(arguments)
	if err != nil {
		encoded = []byte("{}")
	}
	return &sessionsv1.ToolCall{Id: "codex_" + item.Type + "_" + item.ID, Name: name, Arguments: string(encoded)}, true
}

// object returns raw JSON objects unchanged to preserve exact numbers, wrapping non-object JSON values.
func object(raw json.RawMessage) any {
	raw = bytes.TrimSpace(raw)
	switch {
	case len(raw) == 0 || !json.Valid(raw) || string(raw) == "null":
		return map[string]any{}
	case raw[0] == '{':
		return raw
	}
	return map[string]any{"arguments": raw}
}

// upper matches an uppercase ASCII letter, compiled on first use.
var upper = lazyRegexp(`[A-Z]`)

// snake converts camelCase identifiers to snake_case.
func snake(name string) string {
	return upper().ReplaceAllStringFunc(name, func(letter string) string { return "_" + strings.ToLower(letter) })
}

// answered converts a completed Codex tool item into a stored tool result message.
func answered(item appserver.Item, call *sessionsv1.ToolCall) *sessionsv1.Message {
	message := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: call.GetId(), ToolName: call.GetName()}
	failed := slices.Contains(appserver.Unsuccessful, item.Status)
	switch item.Type {
	case appserver.ItemCommand:
		message.Text = commandResult(item)
		failed = failed || item.ExitCode != nil && *item.ExitCode != 0
	case appserver.ItemFileChange:
		var paths, shown []string
		for _, change := range item.Changes {
			paths = append(paths, change.Path)
			shown = append(shown, changeDiff(change))
		}
		switch item.Status {
		case "declined":
			message.Text = filesRefused
		case "failed":
			message.Text = "Changing " + strs.And(paths) + " failed."
		default:
			message.Text = "Changed " + strs.And(paths) + "."
		}
		message.Shown = strings.Join(shown, "\n")
	case appserver.ItemMCPToolCall:
		message.Text, message.Media = mcpResult(item)
		var problem struct {
			Message string `json:"message"`
		}
		if len(item.Error) > 0 && string(item.Error) != "null" {
			failed = true
			json.Unmarshal(item.Error, &problem)
			message.Text = cmp.Or(problem.Message, string(item.Error))
		}
	case appserver.ItemWebSearch:
		message.Text = "Searched the web for “" + item.Query + "”."
		var action struct {
			Type    string `json:"type"`
			URL     string `json:"url"`
			Pattern string `json:"pattern"`
		}
		if json.Unmarshal(item.Action, &action) == nil && action.URL != "" {
			message.Text = "Opened " + action.URL + "."
			if action.Pattern != "" {
				message.Text = "Searched for “" + action.Pattern + "” in " + action.URL + "."
			}
		}
	case appserver.ItemImageView:
		message.Text = "Viewed image " + item.Path + "."
		if picture := pictureOf(item.Path); picture != nil {
			message.Media = []*sessionsv1.Media{picture}
		}
	case appserver.ItemImageMade:
		message.Text = "Generated an image."
		if item.SavedPath != "" {
			message.Text = "Generated an image saved to " + item.SavedPath + "."
		}
		if picture := pictureOf(item.SavedPath); picture != nil {
			message.Media = []*sessionsv1.Media{picture}
		} else if picture := encodedPicture(item.Result); picture != nil {
			message.Media = []*sessionsv1.Media{picture}
		}
	case appserver.ItemCollabAgent:
		var states []string
		for _, id := range slices.Sorted(maps.Keys(item.AgentsStates)) {
			var state struct {
				Status  string `json:"status"`
				Message string `json:"message"`
			}
			json.Unmarshal(item.AgentsStates[id], &state)
			states = append(states, strings.TrimSpace("Agent "+id+": "+state.Status+" "+state.Message))
		}
		message.Text = cmp.Or(strings.Join(states, "\n"), "Message sent to Codex subagents.")
	}
	message.Failed = failed
	return message
}

// mcpResult extracts text and image attachments from an MCP tool result payload.
func mcpResult(item appserver.Item) (string, []*sessionsv1.Media) {
	var result struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Data     string `json:"data"`
			MimeType string `json:"mimeType"`
		} `json:"content"`
		Structured json.RawMessage `json:"structuredContent"`
	}
	if len(item.Result) == 0 || json.Unmarshal(item.Result, &result) != nil {
		return "", nil
	}
	var texts []string
	var media []*sessionsv1.Media
	for _, part := range result.Content {
		switch part.Type {
		case "text":
			texts = append(texts, part.Text)
		case "image":
			if data, err := base64.StdEncoding.DecodeString(part.Data); err == nil && len(data) <= pictureSize {
				media = append(media, &sessionsv1.Media{MimeType: part.MimeType, Data: data})
			}
		}
	}
	text := strings.Join(texts, "\n")
	if text == "" && len(result.Structured) > 0 && string(result.Structured) != "null" {
		text = string(result.Structured)
	}
	return capped(text), media
}

// changeDiff formats a fileChange entry as a unified diff for display.
func changeDiff(change appserver.Change) string {
	switch change.Kind.Type {
	case appserver.ChangeAdd:
		return diff.Files("", change.Diff, change.Path)
	case appserver.ChangeDelete:
		return diff.Files(change.Diff, "", change.Path)
	}
	patch, moved, _ := strings.Cut(change.Diff, "\n\nMoved to: ")
	if !strings.HasPrefix(patch, "--- ") {
		to := change.Path
		if moved = strings.TrimSpace(moved); moved != "" {
			to = moved
		}
		patch = "--- a/" + change.Path + "\n+++ b/" + to + "\n" + patch
	}
	return strings.TrimRight(patch, "\n") + "\n"
}

// pictureOf loads a local image file within pictureSize, verifying its MIME type and magic bytes.
func pictureOf(path string) *sessionsv1.Media {
	if path == "" {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > pictureSize {
		return nil
	}
	kind := mime.TypeByExtension(strings.ToLower(filepath.Ext(path)))
	if !strings.HasPrefix(kind, "image/") {
		return nil
	}
	// Bound the read and verify content-type magic bytes for untrusted paths from Codex.
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, pictureSize+1))
	if err != nil || len(data) > pictureSize || !strings.HasPrefix(http.DetectContentType(data), "image/") {
		return nil
	}
	return &sessionsv1.Media{MimeType: kind, Data: data}
}

// encodedPicture decodes a base64 image payload from raw JSON.
func encodedPicture(raw json.RawMessage) *sessionsv1.Media {
	var text string
	if json.Unmarshal(raw, &text) != nil || text == "" {
		return nil
	}
	text = text[strings.Index(text, ",")+1:]
	data, err := base64.StdEncoding.DecodeString(text)
	if err != nil || len(data) > pictureSize {
		return nil
	}
	kind := http.DetectContentType(data)
	if !strings.HasPrefix(kind, "image/") {
		return nil
	}
	return &sessionsv1.Media{MimeType: kind, Data: data}
}

// commandResult is the result of a Codex command in the shape the terminal tool reports one: its output, its exit code (null when Codex
// did not report it) and whether it was declined. A declined command, and one that succeeded without printing, say so in output.
func commandResult(item appserver.Item) string {
	result := map[string]any{"output": capped(item.AggregatedOutput), "exit_code": nil, "declined": item.Status == "declined"}
	if item.ExitCode != nil {
		result["exit_code"] = *item.ExitCode
	}
	switch {
	case item.Status == "declined":
		result["output"] = commandRefused
	case strings.TrimSpace(item.AggregatedOutput) == "" && (item.ExitCode == nil || *item.ExitCode == 0):
		result["output"] = commandSilent
	}
	return tools.JSON(result)
}

// planStatuses maps Codex plan step statuses to session task list statuses. A status Codex adds later counts as pending.
var planStatuses = map[string]string{"pending": "pending", "inProgress": "in_progress", "completed": "completed"}

// planRevision returns the revision for the next Codex plan in a session: one more than both last, the revision this thread wrote
// before, and every plan revision in messages, so the session task list only moves forward across turns, restarts and compactions.
func planRevision(messages []*sessionsv1.Message, last int) int {
	newest := last
	for _, message := range messages {
		if message.GetRole() != sessionsv1.Role_ROLE_TOOL || message.GetToolName() != ToolPlan {
			continue
		}
		var list struct {
			Revision int `json:"revision"`
		}
		// A plan result is its task list followed by the plan in words, so only the leading value is read.
		if json.NewDecoder(strings.NewReader(message.GetText())).Decode(&list) == nil && list.Revision > newest {
			newest = list.Revision
		}
	}
	return newest + 1
}

// planned converts the nth Codex plan update in a turn into a synthetic plan ToolCall and its tool result message. The result is the
// session task list at revision, {"todos":[{"id","content","status"}],"revision":n}, followed by the plan in words.
func planned(turn string, n, revision int, plan appserver.Plan) (*sessionsv1.ToolCall, *sessionsv1.Message) {
	encoded, err := json.Marshal(plan)
	if err != nil {
		encoded = []byte("{}")
	}
	call := &sessionsv1.ToolCall{Id: fmt.Sprintf("codex_plan_%s_%d", turn, n), Name: ToolPlan, Arguments: string(encoded)}
	todos := make([]map[string]string, 0, len(plan.Plan))
	var lines []string
	if plan.Explanation != "" {
		lines = append(lines, plan.Explanation)
	}
	marks := map[string]string{"completed": "[x]", "in_progress": "[~]", "pending": "[ ]"}
	for i, step := range plan.Plan {
		status := cmp.Or(planStatuses[step.Status], "pending")
		todos = append(todos, map[string]string{"id": strconv.Itoa(i + 1), "content": step.Step, "status": status})
		lines = append(lines, marks[status]+" "+step.Step)
	}
	text := strings.TrimRight(tools.JSON(map[string]any{"todos": todos, "revision": revision}), "\n") + "\n\n" +
		cmp.Or(strings.Join(lines, "\n"), "Plan is empty.")
	return call, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: call.GetId(), ToolName: ToolPlan, Text: text}
}
