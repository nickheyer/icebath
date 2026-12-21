package slash

import (
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/slash/views"
	"github.com/nickheyer/icebath/v2/internal/status"
)

// Register adds /lsp to registry. told is this feature's own status, which the command answers with for a client that has no
// lsp view.
func Register(registry *slash.Registry, told status.Registrant) {
	command := views.Status("lsp", "[@profile] [add|<server>]", "Check edited code for errors with language servers",
		"No language server is set up for this profile.", told)
	registry.Register(slash.Commands{command})
}
