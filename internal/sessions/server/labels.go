package server

import (
	"cmp"
	"encoding/json"
	"strings"
	"unicode"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/toolsearch"
)

// Kinds of tool labels: where the labelled call runs.
const (
	labelTool = "tool"
	labelMCP  = "mcp"
)

// Emoji of the labels that no registered tool supplies.
const (
	signMCP      = "🔌"
	signSearch   = "🔎"
	signDescribe = "📖"
	signUnknown  = "⚙\ufe0f"
)

// labelPreview caps the argument preview a label carries.
const labelPreview = 120

// Labelled returns message with a readable label on every tool call it carries, so a client renders what a call does without
// parsing tool names. A bridged call gets one label for each call it carries. The message itself is returned when it has no tool
// calls, and it is never changed in place.
func Labelled(registry *tools.Registry, message *sessionsv1.Message) *sessionsv1.Message {
	if registry == nil || len(message.GetToolCalls()) == 0 {
		return message
	}
	out := proto.CloneOf(message)
	for _, call := range out.GetToolCalls() {
		call.Labels = labelsOf(registry, call.GetName(), cmp.Or(call.GetShown(), call.GetArguments()))
	}
	return out
}

// labelsOf describes one model-facing call: the tool search bridge by what it looks up or carries, any other tool by itself.
func labelsOf(registry *tools.Registry, name, arguments string) []*sessionsv1.ToolLabel {
	switch name {
	case tools.SearchTool:
		first := ""
		for _, query := range listed(arguments, "queries") {
			if first = strings.TrimSpace(query); first != "" {
				break
			}
		}
		return []*sessionsv1.ToolLabel{labelled(labelTool, "Searching tools", strs.Line(first), signSearch, name, "")}
	case tools.DescribeTool:
		return []*sessionsv1.ToolLabel{labelled(labelTool, "Reading tool details", strs.Count(len(listed(arguments, "names")), "tool"),
			signDescribe, name, "")}
	case tools.CallTool:
		calls, refusal := toolsearch.Calls(cmp.Or(strings.TrimSpace(arguments), "{}"))
		if refusal != "" {
			return nil
		}
		labels := make([]*sessionsv1.ToolLabel, 0, len(calls))
		for _, call := range calls {
			if strings.TrimSpace(call.Name) == "" {
				labels = append(labels, labelled(labelTool, "Unnamed call", "", signUnknown, "", ""))
				continue
			}
			labels = append(labels, labelOf(registry, call.Name, call.Arguments))
		}
		return labels
	}
	return []*sessionsv1.ToolLabel{labelOf(registry, name, arguments)}
}

// labelOf describes one tool by name: a tool of an MCP server by the server and the action, any other tool by its title.
func labelOf(registry *tools.Registry, name, arguments string) *sessionsv1.ToolLabel {
	def, known := registry.Def(name)
	if !known {
		return labelled(labelTool, titled(name), "", signUnknown, name, "")
	}
	preview := strs.Clip(def.SubjectOf(arguments), labelPreview)
	if def.MCP == "" {
		return labelled(labelTool, def.Label(), "", def.Sign(), name, preview)
	}
	// The tool part follows the last double underscore of the model-facing name.
	action := name
	if at := strings.LastIndex(name, "__"); at >= 0 {
		action = name[at+2:]
	}
	return labelled(labelMCP, titled(def.MCP), strings.ToLower(spaced(action)), signMCP, name, preview)
}

// labelled builds a label, rendering its text as the app followed by the action when there is one.
func labelled(kind, app, action, emoji, name, preview string) *sessionsv1.ToolLabel {
	text := app
	if action != "" {
		text = app + " · " + action
	}
	return &sessionsv1.ToolLabel{Kind: kind, App: app, Action: action, Emoji: emoji, Text: text, Name: name, Preview: preview}
}

// spaced replaces the separators of an identifier with single spaces.
func spaced(identifier string) string {
	return strings.Join(strings.FieldsFunc(identifier, func(r rune) bool { return r == '_' || r == '-' || unicode.IsSpace(r) }), " ")
}

// titled turns an identifier such as "issue-tracker" into a title such as "Issue Tracker".
func titled(identifier string) string {
	words := strings.Fields(spaced(identifier))
	for i, word := range words {
		first := []rune(word)
		first[0] = unicode.ToUpper(first[0])
		words[i] = string(first)
	}
	if len(words) == 0 {
		return identifier
	}
	return strings.Join(words, " ")
}

// listed reads the string list under key from JSON arguments. A single string counts as a list of one.
func listed(arguments, key string) []string {
	var top map[string]json.RawMessage
	if json.Unmarshal([]byte(arguments), &top) != nil {
		return nil
	}
	var many []string
	if json.Unmarshal(top[key], &many) == nil {
		return many
	}
	var one string
	if json.Unmarshal(top[key], &one) == nil && one != "" {
		return []string{one}
	}
	return nil
}
