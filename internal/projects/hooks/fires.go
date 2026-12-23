package hooks

import "github.com/lotekrelay/icebath/v2/internal/hooks"

// Fires lists hook events emitted by the projects package.
var Fires = []hooks.Site{
	{Point: hooks.SessionMove, By: "projects", When: "when a session moves to another folder"},
}
