package speech

import "github.com/nickheyer/icebath/v2/internal/hooks"

// The moments of speech the hook points hear of, which the hooks screen and Doctor say of each point
var Fires = []hooks.Site{
	{Point: hooks.PreTranscription, By: "speech", When: "before a recording is turned into text"},
}
