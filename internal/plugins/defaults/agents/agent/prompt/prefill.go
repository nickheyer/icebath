package prompt

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// roleOf maps the role name written in an example message to its message role, and reports whether the name is known.
func roleOf(name string) (sessionsv1.Role, bool) {
	switch name {
	case "system":
		return sessionsv1.Role_ROLE_SYSTEM, true
	case "user":
		return sessionsv1.Role_ROLE_USER, true
	case "assistant":
		return sessionsv1.Role_ROLE_ASSISTANT, true
	case "tool":
		return sessionsv1.Role_ROLE_TOOL, true
	}
	return sessionsv1.Role_ROLE_UNSPECIFIED, false
}

// Prefill loads example messages from ICEBATH_PREFILL_MESSAGES_FILE or PrefillMessagesFile, resolving relative paths from the profile directory.
func Prefill(settings *config.Config, client *tools.Client) ([]*sessionsv1.Message, error) {
	path := strings.TrimSpace(settings.GetString(agentconfig.PrefillMessagesFile))
	if named, _ := client.Lookup(settings, "ICEBATH_PREFILL_MESSAGES_FILE"); client != nil && strings.TrimSpace(named) != "" {
		path = strings.TrimSpace(named)
	}
	if path == "" {
		return nil, nil
	}
	if path = fsx.ExpandHome(path); !filepath.IsAbs(path) {
		path = filepath.Join(settings.ProfileDir(settings.Profile()), path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("Example messages file %s could not be read, so the session starts without it. %s", path, Cause(err, "read"))
	}
	var rows []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
		Calls   []struct {
			ID       string `json:"id"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
		CallID string `json:"tool_call_id"`
	}
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &rows); err != nil {
		return nil, fmt.Errorf("Example messages file %s is not a valid JSON message array, so the session starts without it: %s.", path,
			strings.TrimSuffix(err.Error(), "."))
	}
	messages := make([]*sessionsv1.Message, 0, len(rows))
	for i, row := range rows {
		role, ok := roleOf(row.Role)
		if !ok {
			return nil, fmt.Errorf("Message %d in example messages file %s has invalid role %q (expected system, user, assistant, or tool).", i+1,
				path, row.Role)
		}
		message := &sessionsv1.Message{Role: role, Text: content(row.Content), ToolCallId: row.CallID}
		for _, call := range row.Calls {
			message.ToolCalls = append(message.ToolCalls, &sessionsv1.ToolCall{Id: call.ID, Name: call.Function.Name, Arguments: call.Function.Arguments})
		}
		messages = append(messages, message)
	}
	return messages, nil
}

// Extracts text from a JSON string or array of text content parts.
func content(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	json.Unmarshal(raw, &parts)
	var texts []string
	for _, part := range parts {
		if part.Type == "text" {
			texts = append(texts, part.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// Cause formats a file operation error into a concise user-facing sentence.
func Cause(err error, doing string) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "File does not exist."
	case errors.Is(err, fs.ErrPermission):
		return "Permission denied to " + doing + " it."
	}
	var path *fs.PathError
	if errors.As(err, &path) {
		err = path.Err
	}
	return strs.Full(err.Error())
}
