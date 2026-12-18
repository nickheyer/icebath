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

// settledWord returns the suffix appended to the header for how an operation settled, or "" for an unknown way.
func settledWord(settled string) string {
	switch settled {
	case "continue":
		return "the agent continued"
	case "deadline":
		return "time ran out"
	case "interrupt":
		return "it was stopped"
	}
	return ""
}

// results renders MCP tool calls and manage_connections calls in the conversation view.
type results struct{}

func (r *results) Views() []toolsapp.View {
	return []toolsapp.View{
		{Tool: mcptools.View, Result: r.content, Fails: true},
		{Tool: mcptools.Manage, Line: manageLine, Result: manageResult},
	}
}

// content renders an MCP tool result or call failure.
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
		if name = plain(name); name != "" {
			names = append(names, name)
		}
	}
	return strings.TrimSpace(cmp.Or(actionVerb(args.Action), plain(args.Action)) + " " + strings.Join(names, ", "))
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

// targetLine formats a connection target status row, sanitized for single-line display.
func targetLine(name, state, detail string, tools int, look theme.Theme) (string, string) {
	line, mark := plain(name)+" · "+cmp.Or(targetWord(state), plain(state)), look.Glyphs.Bullet
	if state == "connected" && tools > 0 {
		line += " · " + strs.Count(tools, "tool")
	}
	if detail = plain(detail); detail != "" {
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
		if link := plain(target.ConnectURL); link != "" {
			lines = append(lines, render.Warm(link, look))
		}
		if failure := plain(target.DiscoveryError); failure != "" {
			lines = append(lines, render.Dim(failure, look))
		}
		// Indent OAuth links and discovery errors under the server row.
		shown.Rows = append(shown.Rows, render.Item(mark, lines, width)...)
	}
	shown.Head = fmt.Sprintf("%d of %d connected", connected, len(outcome.Targets))
	if word := settledWord(outcome.Settled); word != "" {
		shown.Head += ", then " + word
	}
	return shown
}
