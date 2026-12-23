package tools

import "github.com/lotekrelay/icebath/v2/internal/hooks"

// Fires lists the hook sites the tools fire, for the hooks listing and doctor diagnostics.
var Fires = []hooks.Site{
	{Point: hooks.PreToolCall, By: "the tools", When: "before each tool call runs"},
	{Point: hooks.PostToolCall, By: "the tools", When: "after each tool call, with its result"},
	{Point: hooks.TransformToolResult, By: "the tools", When: "as the result of a tool call is about to reach the model"},
	{Point: hooks.PreVerify, By: "the tools", When: "as a reply that changed code is about to end"},
}
