package app

import (
	"cmp"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/mcp"
	mcptools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Words a settled operation's head ends with, by how it settled
var settledWords = map[string]string{"continue": "the agent continued", "deadline": "time ran out", "interrupt": "it was stopped"}

// How a window shows the MCP tools: the tools of the servers by the content of their results, its pictures drawn. manage_connections its
// action and servers on its line and each server's outcome under it
type results struct{}

func (r *results) Views() []toolsapp.View {
	return []toolsapp.View{
		{Tool: mcptools.View, Result: r.content, Fails: true},
		{Tool: mcptools.Manage, Line: manageLine, Result: manageResult},
	}
}

// What a server's tool handed back, by the content types of MCP, as the call kept it for the user, otherwise as the text and structured
// content the model was handed. A call that failed before the server answered as the sentence that says why
func (r *results) content(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var result mcp.CallToolResult
	if strings.TrimSpace(call.Display) != "" && json.Unmarshal([]byte(call.Display), &result) == nil {
		return toolsapp.Content(&result, width, look)
	}
	var handed struct {
		Result     any `json:"result"`
		Structured any `json:"structuredContent"`
	}
	if call.Failed || !call.Decode(&handed) {
		return toolsapp.Failure(call, look)
	}
	result.StructuredContent = handed.Structured
	switch text := handed.Result.(type) {
	case string:
		result.Content = []*mcp.ContentBlock{{Type: "text", Text: text}}
	case nil:
	default:
		result.StructuredContent = text
	}
	return toolsapp.Content(&result, width, look)
}

func manageLine(call toolsapp.Call) string {
	var args struct {
		Action     string            `json:"action"`
		Connectors []json.RawMessage `json:"connectors"`
	}
	if !call.Args(&args) {
		return ""
	}
	var names []string
	for _, raw := range args.Connectors {
		var name string
		if json.Unmarshal(raw, &name) != nil {
			var named struct {
				Name string `json:"name"`
			}
			json.Unmarshal(raw, &named)
			name = named.Name
		}
		if name = strings.TrimSpace(name); name != "" {
			names = append(names, name)
		}
	}
	return strings.TrimSpace(cmp.Or(verbs[args.Action], args.Action) + " " + strings.Join(names, ", "))
}

type manageOutcome struct {
	Settled string `json:"settled_by"`
	Status  string `json:"status"`
	Targets []struct {
		Name           string   `json:"name"`
		State          string   `json:"state"`
		Detail         string   `json:"detail"`
		ConnectURL     string   `json:"connect_url"`
		Tools          []string `json:"tools"`
		DiscoveryError string   `json:"discovery_error"`
	} `json:"targets"`
}

// targetLine returns a connection target's mark and line, colored by state. The line holds its name, its state in words, its tool count
// for a connected target, and its detail. The tool result and the connection card both use it, so targets look the same in both.
func targetLine(name, state, detail string, tools int, look theme.Theme) (string, string) {
	line, mark := name+" · "+cmp.Or(targetWords[state], state), look.Glyphs.Bullet
	if state == "connected" && tools > 0 {
		line += " · " + strs.Count(tools, "tool")
	}
	if detail = strings.TrimSpace(detail); detail != "" {
		line += " · " + detail
	}
	switch state {
	case "connected":
		return render.Good(look.Glyphs.Check, look), render.Good(line, look)
	case "failed":
		return render.Warm(look.Glyphs.Fail, look), render.Warm(line, look)
	case "skipped", "not_connected":
		return render.Dim(look.Glyphs.Skip, look), render.Dim(line, look)
	}
	return mark, line
}

func manageResult(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var outcome manageOutcome
	if !call.Decode(&outcome) {
		return toolsapp.Failure(call, look)
	}
	if len(outcome.Targets) == 0 {
		return &toolsapp.Shown{Head: render.Dim("No servers", look)}
	}
	connected := 0
	shown := &toolsapp.Shown{Open: true}
	for _, target := range outcome.Targets {
		if target.State == "connected" {
			connected++
		}
		mark, row := targetLine(target.Name, target.State, target.Detail, len(target.Tools), look)
		lines := []string{row}
		if target.ConnectURL != "" {
			lines = append(lines, render.Warm(target.ConnectURL, look))
		}
		if target.DiscoveryError != "" {
			lines = append(lines, render.Dim(target.DiscoveryError, look))
		}
		// The address to sign in at and the discovery error hang under the server's name, past its mark
		shown.Rows = append(shown.Rows, render.Item(mark, lines, width)...)
	}
	shown.Head = fmt.Sprintf("%d of %d connected", connected, len(outcome.Targets))
	if word := settledWords[outcome.Settled]; word != "" {
		shown.Head += ", then " + word
	}
	return shown
}
