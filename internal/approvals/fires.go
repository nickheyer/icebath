package approvals

import "github.com/nickheyer/icebath/v2/internal/hooks"

// The moments of the approvals the hook points hear of, which the hooks screen and Doctor say of each point
var Fires = []hooks.Site{
	{Point: hooks.PreApprovalRequest, By: "the approvals", When: "before you are asked to approve a command or an action"},
	{Point: hooks.PostApprovalResponse, By: "the approvals", When: "once an approval was given, refused or not answered in time"},
	{Point: hooks.HumanInputRequest, By: "the approvals", When: "as you are asked to approve something"},
	{Point: hooks.HumanInputResolved, By: "the approvals", When: "once what you were asked was answered"},
}
