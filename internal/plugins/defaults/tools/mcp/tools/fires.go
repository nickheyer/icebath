package tools

import "github.com/lotekrelay/icebath/v2/internal/hooks"

// Fires lists the hook sites invoked by MCP servers for display in the hooks UI and diagnostics.
var Fires = []hooks.Site{
	{Point: hooks.PreApprovalRequest, By: "MCP servers",
		When: "before prompting for a server request or allowing a server event to trigger a run"},
	{Point: hooks.PostApprovalResponse, By: "MCP servers", When: "after a server approval prompt is answered, denied, or canceled"},
}
