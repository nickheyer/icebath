package terminal

import "github.com/lotekrelay/icebath/v2/internal/hooks"

// Fires lists the hook sites emitted by the terminal package.
var Fires = []hooks.Site{
	{Point: hooks.TransformTerminalOutput, By: "the terminal", When: "when reading output from a background command"},
	{Point: hooks.HumanInputRequest, By: "the terminal", When: "when requesting a sudo password from user terminals without a session"},
	{Point: hooks.HumanInputResolved, By: "the terminal", When: "when a sudo password prompt is answered, declined, or canceled"},
}
