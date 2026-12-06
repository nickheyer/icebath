package bitwarden

import (
	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	packagesapp "github.com/nickheyer/icebath/v2/internal/packages/app"
	bitwardenconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/config"
	bitwardenpackages "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/packages"
	"github.com/nickheyer/icebath/v2/internal/profile"
	secretsapp "github.com/nickheyer/icebath/v2/internal/secrets/app"
)

type programs struct{}

// Adds to the page of bws in Programs the row that opens Bitwarden in Secret stores, which reads your keys with it
func registerPrograms(registry *packagesapp.Registry) {
	registry.Register(programs{})
}

func (programs) Programs(*connect.Client) []packagesapp.Program {
	return []packagesapp.Program{{Name: bitwardenpackages.Bws, Actions: []packagesapp.Action{{Title: "Bitwarden",
		About: "Open Bitwarden in Secret stores, which reads your API keys with it", Verb: "open",
		Run: func(p *packagesapp.Page) tea.Cmd {
			return p.Kit.Open(secretsapp.Screen, profile.Join(p.Profile, bitwardenconfig.Name))
		}}}}}
}
