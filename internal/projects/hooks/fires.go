package hooks

import "github.com/nickheyer/icebath/v2/internal/hooks"

// The moments of the projects the hook points hear of, which the hooks screen and Doctor say of each point
var Fires = []hooks.Site{
	{Point: hooks.SessionMove, By: "the projects", When: "as a session moves to work in another folder"},
}
