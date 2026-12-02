package tools

import "github.com/nickheyer/icebath/v2/internal/hooks"

// The moments of the terminal tool the hook points hear of, which the hooks screen and Doctor say of each point
var Fires = []hooks.Site{
	{Point: hooks.TransformTerminalOutput, By: "the terminal tool", When: "as the output of a command the agent ran is about to be cut to fit"},
}
