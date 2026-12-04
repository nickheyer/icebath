package tools

import "github.com/nickheyer/icebath/v2/internal/hooks"

// The moments of the MCP servers the hook points hear of, which the hooks screen and Doctor say of each point
var Fires = []hooks.Site{
	{Point: hooks.PreApprovalRequest, By: "the MCP servers",
		When: "before you are asked for a server's request, or whether a server event may reach the agent"},
	{Point: hooks.PostApprovalResponse, By: "the MCP servers", When: "once what a server asked for was answered, refused or given up"},
}
