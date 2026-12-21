package slash

import (
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/slash/views"
	"github.com/nickheyer/icebath/v2/internal/status"
)

// Register adds /verify to registry. told is the plugin's own status, which the command answers with for a client that has no
// verify view.
func Register(registry *slash.Registry, told status.Registrant) {
	registry.Register(slash.Commands{views.Status("verify", "[@profile]", "Build, test and start the project in this folder",
		"Verification is not set up for this profile.", told)})
}
