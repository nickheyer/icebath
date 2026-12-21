package slash

import (
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/slash/views"
	"github.com/nickheyer/icebath/v2/internal/status"
)

// Register adds /browser to registry. told is the browser host's own status, which the command answers with for a client that has
// no browser view.
func Register(registry *slash.Registry, told status.Registrant) {
	registry.Register(slash.Commands{views.Status("browser", "[@profile] [connect [address]|disconnect|status|close-profile|<service>]",
		"Connect the agent to your own browser", "No browser is set up for this profile.", told)})
}
