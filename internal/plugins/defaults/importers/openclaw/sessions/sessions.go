// Conversations of OpenClaw on this computer, read from the JSONL files it keeps for each of its agents, for icebath to import
package sessions

import (
	"cmp"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// What an imported conversation keeps as its source
const Name = "openclaw"

// Where OpenClaw kept its state under the home folder, a folder of each name it went by, its current name first
var folders = []string{"~/.openclaw", "~/.clawdbot", "~/.moltbot"}

type registrant struct{}

func Register(registry *sessions.Registry) {
	registry.Register(registrant{})
}

// Stores returns nil because the importer does not store any sessions. It only imports OpenClaw sessions
func (registrant) Stores() map[string]sessions.Store { return nil }

func (registrant) Importers() []sessions.Importer {
	return []sessions.Importer{{Name: Name, Title: "OpenClaw", Root: root, Files: files, Owns: owns, Parse: parse}}
}

// Folder of the agents of OpenClaw: in the folder OPENCLAW_STATE_DIR names, otherwise the first of its folders there in the home folder of
// the profile, otherwise the current one's
func root(getenv func(string) string) string {
	if named := strings.TrimSpace(getenv("OPENCLAW_STATE_DIR")); named != "" {
		if path := fsx.ExpandFrom(named, getenv); fsx.IsDir(path) {
			return filepath.Join(path, "agents")
		}
	}
	for _, folder := range folders {
		if path := fsx.ExpandFrom(folder, getenv); fsx.IsDir(path) {
			return filepath.Join(path, "agents")
		}
	}
	return filepath.Join(fsx.ExpandFrom(folders[0], getenv), "agents")
}

// Session files of every agent
func files(root string) []string {
	paths, _ := filepath.Glob(filepath.Join(root, "*", "sessions", "*.jsonl"))
	return paths
}

// Whether a path is a session file of OpenClaw: inside its agents, or in one of its folders
func owns(path, root string) bool {
	slashed := filepath.ToSlash(path)
	return fsx.Within(path, root) || strings.Contains(slashed, "/.openclaw/") || strings.Contains(slashed, "/.clawdbot/") ||
		strings.Contains(slashed, "/.moltbot/")
}

// Time of a line, written as text or as milliseconds
func stamp(value any) *timestamppb.Timestamp {
	switch v := value.(type) {
	case string:
		return sessions.Stamp(v)
	case float64:
		if v > 1e11 {
			return timestamppb.New(time.UnixMilli(int64(v)))
		}
		return timestamppb.New(time.Unix(int64(v), 0))
	}
	return nil
}

// The conversation of a session file: the header of the session for its id and folder, then each message of the user, the agent and
// the tools, read whether a line holds the message itself or carries it under message
func parse(path string) (*sessions.Imported, error) {
	objects, modified, err := sessions.Lines(path)
	if err != nil {
		return nil, err
	}
	f := &sessions.Imported{Importer: Name, Path: path, Modified: modified}
	for _, object := range objects {
		if transport.Text(object["type"]) == "session" {
			f.ID = cmp.Or(f.ID, transport.Text(object["id"]))
			f.Directory = cmp.Or(f.Directory, transport.Text(object["cwd"]))
			continue
		}
		message, _ := object["message"].(map[string]any)
		if message == nil {
			if _, ok := object["role"]; ok {
				message = object
			}
		}
		if message == nil {
			continue
		}
		for _, m := range messages(message) {
			m.Time = cmp.Or(stamp(object["timestamp"]), stamp(message["timestamp"]))
			f.Messages = append(f.Messages, m)
		}
	}
	f.Settle()
	return f, nil
}

// Turns one message of OpenClaw into messages here: the text of a person, the text, reasoning and tool calls of a reply, and the result of
// a tool
func messages(message map[string]any) []*sessionsv1.Message {
	role := transport.Text(message["role"])
	if role == "toolResult" || role == "tool" {
		return []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: cmp.Or(transport.Text(message["toolCallId"]),
			transport.Text(message["tool_call_id"])), Text: text(message["content"]), Failed: message["isError"] == true}}
	}
	if role != "user" && role != "assistant" {
		return nil
	}
	if content, ok := message["content"].(string); ok {
		return sessions.Said(role, content, "")
	}
	blocks, _ := message["content"].([]any)
	var texts, reasoning []string
	var calls []*sessionsv1.ToolCall
	var results []*sessionsv1.Message
	for _, raw := range blocks {
		block, _ := raw.(map[string]any)
		switch transport.Text(block["type"]) {
		case "text":
			if t := strings.TrimSpace(transport.Text(block["text"])); t != "" {
				texts = append(texts, t)
			}
		case "thinking":
			if t := strings.TrimSpace(transport.Text(block["thinking"])); t != "" {
				reasoning = append(reasoning, t)
			}
		case "image":
			texts = append(texts, "[image]")
		case "toolCall", "tool_use":
			arguments := block["arguments"]
			if arguments == nil {
				arguments = block["input"]
			}
			data, _ := json.Marshal(arguments)
			calls = append(calls, &sessionsv1.ToolCall{Id: transport.Text(block["id"]), Name: cmp.Or(transport.Text(block["name"]), "tool"),
				Arguments: string(data)})
		case "tool_result":
			results = append(results, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: transport.Text(block["tool_use_id"]),
				Text: text(block["content"]), Failed: block["is_error"] == true})
		}
	}
	out := results
	if len(texts) > 0 || len(calls) > 0 || len(reasoning) > 0 {
		out = append(out, sessions.Said(role, strings.Join(texts, "\n\n"), strings.Join(reasoning, "\n\n"))...)
		if len(out) > 0 {
			out[len(out)-1].ToolCalls = calls
		}
	}
	return out
}

// Joins the parts of the content of a tool's result into one text
func text(content any) string {
	if t, ok := content.(string); ok {
		return t
	}
	var parts []string
	list, _ := content.([]any)
	for _, raw := range list {
		part, _ := raw.(map[string]any)
		if t := strings.TrimSpace(transport.Text(part["text"])); t != "" {
			parts = append(parts, t)
		} else if transport.Text(part["type"]) == "image" {
			parts = append(parts, "[image]")
		}
	}
	return strings.Join(parts, "\n\n")
}
