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
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	"github.com/nickheyer/icebath/v2/internal/tools/diff"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Names the steps of Codex's own tools are shown and kept under: Codex's names of those tools after codex_, so none is taken for one of
// icebath's tools of the same name, and every one a name any provider takes in the history of a session sent to it later
const (
	ToolCommand = "codex_exec_command"
	ToolPatch   = "codex_apply_patch"
	ToolSearch  = "codex_web_search"
	ToolPlan    = "codex_update_plan"
	ToolView    = "codex_view_image"
	ToolDraw    = "codex_image_generation"
)

// Start of the names of the steps of Codex's MCP servers and of its agents
const ownPrefix = "codex_"

// CommandSilent, CommandRefused and FilesRefused are the results a command or file change step keeps when it printed nothing or was
// refused. The tool views match them, so they are kept here once.
const (
	CommandSilent  = "The command printed nothing."
	CommandRefused = "The command did not run, because the user or an icebath rule refused it."
	FilesRefused   = "The files were not changed, because the user or an icebath rule refused the change."
)

// resultChars is the model's context budget, in characters, for a result of Codex's own tools: a longer result is cut and ends with
// resultCut. pictureSize is the largest picture a step carries.
const (
	resultChars = 100_000
	pictureSize = 8 << 20
)

// resultCut tells the model and the user that the rest of a tool's result was left out
const resultCut = "\n... [output cut at 100,000 characters]"

// capped gives the text within resultChars, ending with resultCut when it was cut.
func capped(text string) string {
	if utf8.RuneCountInString(text) <= resultChars {
		return text
	}
	return strs.Head(text, resultChars) + resultCut
}

// The call a tool item of the thread makes, as the session keeps a call: an id made of the item's own, so the call and its result meet;
// false for an item that is no call of a tool, or one of icebath's own tools, which the agent keeps itself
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
		name, arguments = ToolPatch, map[string]any{"changes": changes}
	case appserver.ItemMCPToolCall:
		// A tool name is at most 64 characters in the model API's grammar, so a longer one is cut there
		name = ownPrefix + "mcp__" + cmp.Or(item.Server, "mcp") + "__" + cmp.Or(item.Tool, "tool")
		name, arguments = strs.Head(toolName.ReplaceAllString(name, "_"), 64), object(item.Arguments)
	case appserver.ItemWebSearch:
		name, arguments = ToolSearch, map[string]any{"query": item.Query}
	case appserver.ItemImageView:
		name, arguments = ToolView, map[string]any{"path": item.Path}
	case appserver.ItemImageMade:
		name, arguments = ToolDraw, map[string]any{"prompt": item.RevisedPrompt}
	case appserver.ItemCollabAgent:
		name = strs.Head(toolName.ReplaceAllString(ownPrefix+snake(cmp.Or(item.Tool, "agent")), "_"), 64)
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

// The arguments of a call as JSON gives them, an object, kept as written so a number in them stays exact. Other JSON wrapped as one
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

var upper = regexp.MustCompile(`[A-Z]`)

// A name of Codex's in camel case as a tool is named, spawnAgent as spawn_agent
func snake(name string) string {
	return upper.ReplaceAllStringFunc(name, func(letter string) string { return "_" + strings.ToLower(letter) })
}

// What a tool item of the thread gave back, as the session keeps a tool's result: what the model reads, what the user is shown in its
// place where that differs, whether it failed, and the pictures it carries
func answered(item appserver.Item, call *sessionsv1.ToolCall) *sessionsv1.Message {
	message := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: call.GetId(), ToolName: call.GetName()}
	failed := slices.Contains(appserver.Unsuccessful, item.Status)
	switch item.Type {
	case appserver.ItemCommand:
		message.Text = capped(item.AggregatedOutput)
		switch {
		case item.Status == "declined":
			message.Text = CommandRefused
		case item.ExitCode != nil && *item.ExitCode != 0:
			failed = true
			message.Text = strings.TrimRight(message.Text, "\n") + fmt.Sprintf("\n[exit code %d]", *item.ExitCode)
		case strings.TrimSpace(message.Text) == "":
			message.Text = CommandSilent
		}
	case appserver.ItemFileChange:
		var paths, shown []string
		for _, change := range item.Changes {
			paths = append(paths, change.Path)
			shown = append(shown, changeDiff(change))
		}
		switch item.Status {
		case "declined":
			message.Text = FilesRefused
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
				message.Text = "Looked for “" + action.Pattern + "” in " + action.URL + "."
			}
		}
	case appserver.ItemImageView:
		message.Text = "Looked at the picture " + item.Path + "."
		if picture := pictureOf(item.Path); picture != nil {
			message.Media = []*sessionsv1.Media{picture}
		}
	case appserver.ItemImageMade:
		message.Text = "Made a picture."
		if item.SavedPath != "" {
			message.Text = "Made a picture, kept at " + item.SavedPath + "."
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
		message.Text = cmp.Or(strings.Join(states, "\n"), "Codex's agents received the message.")
	}
	message.Failed = failed
	return message
}

// What an MCP tool gave back: the text of its parts, otherwise its structured content, and the pictures among them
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

// A change of a file as a diff a user reads: the whole file as added or taken out, otherwise the diff Codex made, with the file it moved to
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

// A picture file of this computer as a step carries it, nil for none, one too large or no picture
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
	// The path is Codex's, so the file is read no further than a picture may be long, and kept only when its bytes are a picture's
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

// A picture Codex gave as base64 text, nil for none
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

// The plan Codex set, as a call of its plan tool and what the user reads of it
func planned(turn string, n int, plan appserver.Plan) (*sessionsv1.ToolCall, *sessionsv1.Message) {
	encoded, err := json.Marshal(plan)
	if err != nil {
		encoded = []byte("{}")
	}
	call := &sessionsv1.ToolCall{Id: fmt.Sprintf("codex_plan_%s_%d", turn, n), Name: ToolPlan, Arguments: string(encoded)}
	var lines []string
	if plan.Explanation != "" {
		lines = append(lines, plan.Explanation)
	}
	marks := map[string]string{"completed": "[x]", "inProgress": "[~]", "pending": "[ ]"}
	for _, step := range plan.Plan {
		lines = append(lines, cmp.Or(marks[step.Status], "[ ]")+" "+step.Step)
	}
	return call, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: call.GetId(), ToolName: ToolPlan, Text: cmp.Or(strings.Join(lines,
		"\n"), "The plan has no steps.")}
}
