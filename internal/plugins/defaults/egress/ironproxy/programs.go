package ironproxy

import (
	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	packagesapp "github.com/nickheyer/icebath/v2/internal/packages/app"
	ironapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/app"
	ironpackages "github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/packages"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

type programs struct{}

// Adds to the page of iron-proxy in Programs the row that opens the key proxy, which runs it
func registerPrograms(registry *packagesapp.Registry) {
	registry.Register(programs{})
}

func (programs) Programs(*connect.Client) []packagesapp.Program {
	return []packagesapp.Program{{Name: ironpackages.IronProxy, Actions: []packagesapp.Action{{Title: "Proxy",
		About: "Open the key proxy, which keeps your API keys out of Docker sandboxes with it", Verb: "open",
		Run: func(p *packagesapp.Page) tea.Cmd { return p.Kit.Open(ironapp.Screen, profile.Join(p.Profile, "")) }}}}}
}
