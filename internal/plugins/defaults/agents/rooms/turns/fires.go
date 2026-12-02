package turns

import "github.com/nickheyer/icebath/v2/internal/hooks"

// The moments of the rooms the hook points hear of, which the hooks screen and Doctor say of each point
var Fires = []hooks.Site{
	{Point: hooks.RoomMemberActivity, By: "the rooms",
		When: "on what a member of a room does while it answers: a tool call, a piece of its reply, a question, a notice or a failure"},
}
