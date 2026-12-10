package skills

import "github.com/nickheyer/icebath/v2/internal/hooks"

// Fires lists the hook sites emitted by the skills package.
var Fires = []hooks.Site{
	{Point: hooks.SkillLifecycle, By: "skills", When: "when a skill is loaded, read, modified, created, installed, or archived"},
}
