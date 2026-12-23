package speech

import "github.com/lotekrelay/icebath/v2/internal/hooks"

// Fires lists speech hook sites for UI and diagnostics.
var Fires = []hooks.Site{
	{Point: hooks.PreTranscription, By: "speech", When: "before transcribing a recording"},
}
