package programs

import (
	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	packagesapp "github.com/nickheyer/icebath/internal/packages/app"
	cuapp "github.com/nickheyer/icebath/internal/plugins/defaults/tools/computeruse/app"
	cupackages "github.com/nickheyer/icebath/internal/plugins/defaults/tools/computeruse/packages"
	"github.com/nickheyer/icebath/internal/profile"
)

type programs struct{}

// Adds to the page of cua-driver in Programs the row that opens Computer use, where its health and its macOS permissions are
func Register(registry *packagesapp.Registry) {
	registry.Register(programs{})
}

func (programs) Programs(*connect.Client) []packagesapp.Program {
	return []packagesapp.Program{{Name: cupackages.CuaDriver, Actions: []packagesapp.Action{{Title: "Computer",
		About: "Open Computer use, where its health and its macOS permissions are", Verb: "open",
		Run: func(p *packagesapp.Page) tea.Cmd { return p.Kit.Open(cuapp.Screen, profile.Join(p.Profile, "")) }}}}}
}
