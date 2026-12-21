package slash

import (
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/slash/views"
	"github.com/nickheyer/icebath/v2/internal/status"
)

// Register adds /server to registry. told is this feature's own status, which the command answers with for a client that has no
// server view.
func Register(registry *slash.Registry, told status.Registrant) {
	command := views.Status("server", "[@profile]", "Manage local and remote server connections",
		"This profile uses the server built into each client.", told)
	registry.Register(slash.Commands{command})
}
