// Package sessions imports Claude Code conversation transcripts from project JSONL files.
package sessions

import (
	"cmp"
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Name identifies Claude Code as the source of imported sessions.
const Name = "claude"

type registrant struct{}

func Register(registry *sessions.Registry) {
	registry.Register(registrant{})
}

// Stores returns nil: the importer does not store any sessions and only imports Claude Code's sessions.
func (registrant) Stores() map[string]sessions.Store { return nil }

func (registrant) Importers() []sessions.Importer {
	return []sessions.Importer{{Name: Name, Title: "Claude Code", Root: root, Files: files, Owns: owns, Parse: parse}}
}

// root returns the Claude Code projects directory under CLAUDE_CONFIG_DIR or ~/.claude.
func root(getenv func(string) string) string {
	return filepath.Join(fsx.ExpandFrom(cmp.Or(strings.TrimSpace(getenv("CLAUDE_CONFIG_DIR")), "~/.claude"), getenv), "projects")
}

// files returns JSONL transcript paths one directory below root.
func files(root string) []string {
	paths, _ := filepath.Glob(filepath.Join(root, "*", "*.jsonl"))
	return paths
}

// owns reports whether path appears to be a Claude Code session transcript.
func owns(path, root string) bool {
	slashed := filepath.ToSlash(path)
	return fsx.Within(path, root) || strings.Contains(slashed, "/.claude/") ||
		strings.HasSuffix(slashed, ".jsonl") && strings.Contains(strings.ToLower(slashed), "claude")
}

// parse decodes a Claude Code JSONL transcript, skipping sidechain and meta entries.
func parse(path string) (*sessions.Imported, error) {
	objects, modified, err := sessions.Lines(path)
	if err != nil {
		return nil, err
	}
	f := &sessions.Imported{Importer: Name, Path: path, Modified: modified}
	for _, object := range objects {
		switch transport.Text(object["type"]) {
		case "summary":
			if summary := strings.TrimSpace(transport.Text(object["summary"])); summary != "" {
				f.Title = summary
			}
		case "user", "assistant":
			if object["isSidechain"] == true || object["isMeta"] == true {
				continue
			}
			f.Directory = cmp.Or(f.Directory, transport.Text(object["cwd"]))
			f.ID = cmp.Or(f.ID, transport.Text(object["sessionId"]))
			message, _ := object["message"].(map[string]any)
			for _, m := range messages(message) {
				m.Time = sessions.Stamp(transport.Text(object["timestamp"]))
				f.Messages = append(f.Messages, m)
			}
		}
	}
	f.Settle()
	return f, nil
}

// messages converts a Claude Code message payload into icebath session messages.
func messages(message map[string]any) []*sessionsv1.Message {
	role := transport.Text(message["role"])
	if role != "user" && role != "assistant" {
		return nil
	}
	if text, ok := message["content"].(string); ok {
		return sessions.Said(role, text, "")
	}
	blocks, _ := message["content"].([]any)
	var texts, reasoning []string
	var calls []*sessionsv1.ToolCall
	var results []*sessionsv1.Message
	for _, raw := range blocks {
		block, _ := raw.(map[string]any)
		switch transport.Text(block["type"]) {
		case "text":
			if text := strings.TrimSpace(transport.Text(block["text"])); text != "" {
				texts = append(texts, text)
			}
		case "thinking":
			if text := strings.TrimSpace(transport.Text(block["thinking"])); text != "" {
				reasoning = append(reasoning, text)
			}
		case "image":
			texts = append(texts, "[image]")
		case "tool_use":
			arguments, _ := json.Marshal(block["input"])
			calls = append(calls, &sessionsv1.ToolCall{Id: transport.Text(block["id"]), Name: cmp.Or(transport.Text(block["name"]), "tool"),
				Arguments: string(arguments)})
		case "tool_result":
			results = append(results, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: transport.Text(block["tool_use_id"]),
				Text: result(block["content"]), Failed: block["is_error"] == true})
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

// result extracts plain text from a tool_result content string or block array.
func result(content any) string {
	if text, ok := content.(string); ok {
		return text
	}
	var parts []string
	list, _ := content.([]any)
	for _, raw := range list {
		part, _ := raw.(map[string]any)
		if text := strings.TrimSpace(transport.Text(part["text"])); text != "" {
			parts = append(parts, text)
		} else if transport.Text(part["type"]) == "image" {
			parts = append(parts, "[image]")
		}
	}
	return strings.Join(parts, "\n\n")
}
