package tools

import (
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// Counts a call a provider that runs its own tools ran in the session toward the reviews of its session, such as a command the Codex app
// ran: one more call toward a review of the skills, as for every call the agent dispatches but the memory tool and skill_manage. Such a
// call is always one of the provider's own tools, since icebath's tools come back to the agent as calls it dispatches, so one that bears
// the name of the memory tool or of skill_manage changed neither the notes nor the skills: it is counted under the provider's mark, which
// resets nothing
func (n *notes) Ran(call *tools.Call) {
	tool := call.Name
	if tool == Name || tool == skills.ManageTool {
		tool = "provider:" + tool
	}
	n.reviews.Called(call.SessionID, tool)
}
