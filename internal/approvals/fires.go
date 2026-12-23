package approvals

import "github.com/lotekrelay/icebath/v2/internal/hooks"

// Fires lists the approval hook points emitted during approval checks.
var Fires = []hooks.Site{
	{Point: hooks.PreApprovalRequest, By: "approvals", When: "before prompting to approve a command or action"},
	{Point: hooks.PostApprovalResponse, By: "approvals", When: "after an approval is granted, denied, or times out"},
	{Point: hooks.HumanInputRequest, By: "approvals", When: "when prompting for approval"},
	{Point: hooks.HumanInputResolved, By: "approvals", When: "after an approval prompt is resolved"},
}
