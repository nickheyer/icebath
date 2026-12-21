package slash

import (
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/slash/views"
	"github.com/nickheyer/icebath/v2/internal/status"
)

// Register adds /vault to registry. told is this feature's own status, which the command answers with for a client that has no
// vault view.
func Register(registry *slash.Registry, told status.Registrant) {
	command := views.Status("vault", "[@profile] [password manager, key or words to search]", "Manage accounts, cards and addresses for autofill",
		"The autofill vault holds nothing for this profile.", told)
	registry.Register(slash.Commands{command})
}
