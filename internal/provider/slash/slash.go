package slash

import (
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/slash/views"
	"github.com/nickheyer/icebath/v2/internal/status"
)

// Register adds /providers to registry. told is this feature's own status, which the command answers with for a client that has no
// providers view.
func Register(registry *slash.Registry, told status.Registrant) {
	command := views.Status("providers", "[@profile] [words to search]", "Add providers and connect your accounts",
		"This profile has no model provider yet. /setup walks through adding one.", told)
	command.Aliases = []string{"connect", "logins"}
	registry.Register(slash.Commands{command})
}
