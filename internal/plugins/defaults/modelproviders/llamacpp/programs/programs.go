package programs

import (
	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	packagesapp "github.com/nickheyer/icebath/v2/internal/packages/app"
	llamacppapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/app"
	llamacpppackages "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/packages"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

type programs struct{}

// Adds to the page of each engine of llama.cpp in Programs the row that opens Local models, where the models it runs are
func Register(registry *packagesapp.Registry) {
	registry.Register(programs{})
}

func (programs) Programs(*connect.Client) []packagesapp.Program {
	var out []packagesapp.Program
	for _, b := range llamacpppackages.Backends {
		out = append(out, packagesapp.Program{Name: b.Package, Actions: []packagesapp.Action{{Title: "Models",
			About: "Open Local models, where the models this engine runs are picked, downloaded and loaded", Verb: "open",
			Run: func(p *packagesapp.Page) tea.Cmd { return p.Kit.Open(llamacppapp.Screen, profile.Join(p.Profile, "")) }}}})
	}
	return out
}
