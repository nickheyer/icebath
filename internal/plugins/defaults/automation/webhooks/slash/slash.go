package slash

import (
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/slash/views"
	"github.com/nickheyer/icebath/v2/internal/status"
)

// Register adds /webhooks to registry. told is this feature's own status, which the command answers with for a client that has no
// webhooks view.
func Register(registry *slash.Registry, told status.Registrant) {
	command := views.Status("webhooks", "[@profile] [add|events]", "Run the agent when a webhook receives an event",
		"This profile has no webhook.", told)
	registry.Register(slash.Commands{command})
}
