package sessions

import "github.com/nickheyer/icebath/v2/internal/hooks"

// The moments of the sessions the hook points hear of, which the hooks screen and Doctor say of each point
var Fires = []hooks.Site{
	{Point: hooks.SessionDelete, By: "the sessions", When: "as sessions are deleted, pruned, archived or swept"},
}
