package sessions

import "github.com/lotekrelay/icebath/v2/internal/hooks"

// Fires lists the hook sites emitted by the sessions package.
var Fires = []hooks.Site{
	{Point: hooks.SessionDelete, By: "sessions", When: "when sessions are deleted, pruned, archived, or swept"},
}
