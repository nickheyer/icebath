package skills

import "github.com/lotekrelay/icebath/v2/internal/hooks"

// Fires lists the hook sites emitted by the skills package.
var Fires = []hooks.Site{
	{Point: hooks.SkillLifecycle, By: "skills", When: "when a skill is loaded, read, modified, created, installed, or archived"},
	{Point: hooks.HumanInputRequest, By: "skills", When: "when a skill load prompts the user for a missing secret"},
	{Point: hooks.HumanInputResolved, By: "skills", When: "after a skill secret prompt is answered, skipped, cancelled, or times out"},
}
