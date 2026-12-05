// Conversations of the Codex CLI on this computer, read from the rollout files it keeps, for icebath to import
package sessions

import (
	"cmp"
	"encoding/json"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Name an imported conversation keeps as its source
const Name = "codex"

// Start of the name of every session file of Codex
const rollout = "rollout-"

type registrant struct{}

func Register(registry *sessions.Registry) {
	registry.Register(registrant{})
}

// Stores returns nil: the Codex importer has no session store and only imports Codex CLI sessions
func (registrant) Stores() map[string]sessions.Store { return nil }

func (registrant) Importers() []sessions.Importer {
	return []sessions.Importer{{Name: Name, Title: "Codex CLI", Root: root, Files: files, Owns: owns, Parse: parse}}
}

// Folder of the sessions of Codex: under the folder CODEX_HOME of the profile names, otherwise under .codex in the home folder of the
// profile
func root(getenv func(string) string) string {
	return filepath.Join(fsx.ExpandFrom(cmp.Or(strings.TrimSpace(getenv("CODEX_HOME")), "~/.codex"), getenv), "sessions")
}

// Rollout files anywhere under the root, which Codex keeps in folders by date
func files(root string) []string {
	var paths []string
	filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.HasPrefix(entry.Name(), rollout) && strings.HasSuffix(entry.Name(), ".jsonl") {
			paths = append(paths, path)
		}
		return nil
	})
	return paths
}

// Whether a path is a session file of Codex: inside its sessions, in a .codex folder, or named as a rollout
func owns(path, root string) bool {
	return fsx.Within(path, root) || strings.Contains(filepath.ToSlash(path), "/.codex/") || strings.HasPrefix(filepath.Base(path), rollout)
}

// The conversation of a rollout file: its messages, tool calls, their output and reasoning as icebath messages
func parse(path string) (*sessions.Imported, error) {
	objects, modified, err := sessions.Lines(path)
	if err != nil {
		return nil, err
	}
	f := &sessions.Imported{Importer: Name, Path: path, Modified: modified}
	for _, object := range objects {
		payload, ok := object["payload"].(map[string]any)
		if !ok {
			continue
		}
		switch transport.Text(object["type"]) {
		case "session_meta":
			f.Directory = transport.Text(payload["cwd"])
			f.ID = cmp.Or(transport.Text(payload["session_id"]), transport.Text(payload["id"]))
		case "response_item":
			if m := item(payload); m != nil {
				m.Time = sessions.Stamp(transport.Text(object["timestamp"]))
				f.Messages = append(f.Messages, m)
			}
		}
	}
	f.Settle()
	return f, nil
}

// Message of one response item: a message, a tool call, the output of one, or reasoning. nil for anything else
func item(payload map[string]any) *sessionsv1.Message {
	switch transport.Text(payload["type"]) {
	case "message":
		role := transport.Text(payload["role"])
		if role != "user" && role != "assistant" {
			return nil
		}
		var texts []string
		blocks, _ := payload["content"].([]any)
		for _, raw := range blocks {
			block, _ := raw.(map[string]any)
			switch transport.Text(block["type"]) {
			case "input_text", "output_text", "text":
				if text := strings.TrimSpace(transport.Text(block["text"])); text != "" {
					texts = append(texts, text)
				}
			case "input_image", "image":
				texts = append(texts, "[image]")
			}
		}
		said := sessions.Said(role, strings.Join(texts, "\n\n"), "")
		if len(said) == 0 || said[0].GetText() == "" {
			return nil
		}
		return said[0]
	case "function_call", "custom_tool_call", "local_shell_call":
		arguments := cmp.Or(transport.Text(payload["arguments"]), transport.Text(payload["input"]))
		if arguments == "" {
			data, _ := json.Marshal(payload["action"])
			arguments = string(data)
		}
		return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: cmp.Or(transport.Text(payload["call_id"]),
			transport.Text(payload["id"])), Name: cmp.Or(transport.Text(payload["name"]), "shell"), Arguments: arguments}}}
	case "function_call_output", "custom_tool_call_output":
		output := payload["output"]
		text := transport.Text(output)
		if object, ok := output.(map[string]any); ok {
			text = transport.Text(object["content"])
		}
		return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: transport.Text(payload["call_id"]), Text: text}
	case "reasoning":
		var parts []string
		summary, _ := payload["summary"].([]any)
		for _, raw := range summary {
			part, _ := raw.(map[string]any)
			if text := strings.TrimSpace(transport.Text(part["text"])); text != "" {
				parts = append(parts, text)
			}
		}
		if len(parts) == 0 {
			return nil
		}
		return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Reasoning: strings.Join(parts, "\n\n")}
	}
	return nil
}
