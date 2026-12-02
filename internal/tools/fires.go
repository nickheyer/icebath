package tools

import "github.com/nickheyer/icebath/v2/internal/hooks"

// The moments of the tools the hook points hear of, which the hooks screen and Doctor say of each point
var Fires = []hooks.Site{
	{Point: hooks.PreToolCall, By: "the tools", When: "before each tool call runs"},
	{Point: hooks.PostToolCall, By: "the tools", When: "after each tool call, with what came of it"},
	{Point: hooks.TransformToolResult, By: "the tools", When: "as the result of a tool call is about to reach the model"},
	{Point: hooks.PreVerify, By: "the tools", When: "as a reply that changed code is about to end"},
}
