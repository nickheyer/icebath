// How a window shows the calls of the tools extensions register, whose results icebath knows nothing of: by the content types of MCP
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

// View of the results of extensions' tools
type views struct{}

func (v *views) Views() []toolsapp.View {
	return []toolsapp.View{{Tool: installedtools.View, Result: v.result, Fails: true}}
}

// The text an extension's tool handed back as its content: the result of an MCP tool it holds as JSON by its blocks, any other JSON as
// structured content, any other text as its lines; a failure as the sentence that says why, the content it gave under it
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

// Whether every block names its type, as the content of an MCP tool result does
func typed(blocks []*mcp.ContentBlock) bool {
	for _, block := range blocks {
		if block == nil || block.Type == "" {
			return false
		}
	}
	return true
}
