package slash

import (
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/slash/views"
	"github.com/nickheyer/icebath/v2/internal/status"
)

// Register adds /secrets to registry. told is this feature's own status, which the command answers with for a client that has no
// secrets view.
func Register(registry *slash.Registry, told status.Registrant) {
	command := views.Status("secrets", "[@profile] [store or words to search]", "Load API keys from a password manager or a command",
		"No secret store is turned on for this profile. Secret stores in /settings turns one on.", told)
	registry.Register(slash.Commands{command})
}
