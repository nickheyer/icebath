package terminal

import "github.com/nickheyer/icebath/v2/internal/hooks"

// The moments of the terminal the hook points hear of, which the hooks screen and Doctor say of each point
var Fires = []hooks.Site{
	{Point: hooks.TransformTerminalOutput, By: "the terminal", When: "as the output of a command running in the background is read"},
	{Point: hooks.HumanInputRequest, By: "the terminal", When: "as a sudo password is asked at your terminals for work with no session to ask in"},
	{Point: hooks.HumanInputResolved, By: "the terminal", When: "once a sudo password asked at your windows was given, declined or given up"},
}
