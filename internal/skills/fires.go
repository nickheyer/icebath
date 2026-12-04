package skills

import "github.com/nickheyer/icebath/v2/internal/hooks"

// The moments of the skills the hook points hear of, which the hooks screen and Doctor say of each point
var Fires = []hooks.Site{
	{Point: hooks.SkillLifecycle, By: "the skills", When: "when a skill is loaded, read, changed, created, installed or archived"},
}
