package tools

import (
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// Counts a call a provider that runs its own tools ran in the session, such as a command the Codex app ran, as one tool-calling model step
// toward a review of the skills. Such a call is always one of the provider's own tools, since icebath's tools come back to the agent as calls
// it dispatches, so one that bears the name of the memory tool or of skill_manage changed neither the notes nor the skills and starts no
// count again
func (n *notes) Ran(call *tools.Call) {
	n.reviews.Iterated(call.SessionID)
}
