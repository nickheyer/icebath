package slash

import (
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/slash/views"
	"github.com/nickheyer/icebath/v2/internal/status"
)

// Register adds /desktop to registry. told is this feature's own status, which the command answers with for a client that has no
// desktop view.
func Register(registry *slash.Registry, told status.Registrant) {
	command := views.Status("desktop", "[status|start|stop [force]|take [reason]|release [force]|shot|install|switch|keep] [@profile]", "Start, stop or take over the agent desktop",
		"The agent desktop is not set up for this profile.", told)
	command.Aliases = []string{"screen"}
	registry.Register(slash.Commands{command})
}
