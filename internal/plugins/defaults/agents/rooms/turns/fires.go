package turns

import "github.com/lotekrelay/icebath/v2/internal/hooks"

// Fires lists room hook sites exposed to hook management and Doctor checks.
var Fires = []hooks.Site{
	{Point: hooks.RoomMemberActivity, By: "rooms",
		When: "when a room member streams output, calls a tool, asks a question, emits a notice, or fails while replying"},
}
