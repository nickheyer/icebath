package slash

import (
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/slash/views"
	"github.com/nickheyer/icebath/v2/internal/status"
)

// Register adds /programs to registry. told is this feature's own status, which the command answers with for a client that has no
// programs view.
func Register(registry *slash.Registry, told status.Registrant) {
	command := views.Status("programs", "[<program>]", "Install and repair managed programs",
		"Icebath has installed no program for this profile.", told)
	registry.Register(slash.Commands{command})
}
