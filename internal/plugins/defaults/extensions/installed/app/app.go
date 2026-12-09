// The window view for calls to tools that extensions register. icebath does not know their result format in advance, so the view reads
// each result by the MCP content types.
package app

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/mcp"
	installedtools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/tools"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

func Register(registry *toolsapp.Registry) {
	registry.Register(&views{})
}

// views registers the result view for extension tools
type views struct{}

func (v *views) Views() []toolsapp.View {
	return []toolsapp.View{{Tool: installedtools.View, Result: v.result, Fails: true}}
}

// result lays out the text that an extension tool returned. An MCP tool result in JSON shows by its content blocks, any other JSON shows
// as structured content and any other text shows as lines. A failed call without an MCP error result shows the failure sentence first and
// the remaining lines under it.
func (v *views) result(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	result := content(call)
	if call.Failed && !result.IsError {
		return toolsapp.Failure(call, look)
	}
	return toolsapp.Content(result, width, look)
}

// Content of the text by the content types of MCP
func content(call toolsapp.Call) *mcp.CallToolResult {
	var result mcp.CallToolResult
	if call.Decode(&result) && len(result.Content) > 0 && typed(result.Content) {
		return &result
	}
	var value any
	if call.Decode(&value) {
		return &mcp.CallToolResult{StructuredContent: value}
	}
	return &mcp.CallToolResult{Content: []*mcp.ContentBlock{{Type: "text", Text: strings.TrimSpace(call.Result)}}}
}

// typed reports whether every block has a type, like the content blocks in an MCP tool result
func typed(blocks []*mcp.ContentBlock) bool {
	for _, block := range blocks {
		if block == nil || block.Type == "" {
			return false
		}
	}
	return true
}
