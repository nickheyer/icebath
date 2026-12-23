package tools

import "github.com/lotekrelay/icebath/v2/internal/hooks"

// Fires lists the hook sites invoked by the terminal tool.
var Fires = []hooks.Site{
	{Point: hooks.TransformTerminalOutput, By: "the terminal tool", When: "before an agent command's output is truncated to fit"},
}
