package llamacpp

import (
	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	packagesapp "github.com/nickheyer/icebath/v2/internal/packages/app"
	llamacppapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/app"
	llamacpppackages "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/packages"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

type programs struct{}

// Register adds a row on each llama.cpp backend package in Programs to open the llama.cpp screen.
func registerPrograms(registry *packagesapp.Registry) {
	registry.Register(programs{})
}

func (programs) Programs(*connect.Client) []packagesapp.Program {
	var out []packagesapp.Program
	for _, b := range llamacpppackages.Backends {
		out = append(out, packagesapp.Program{Name: b.Package, Actions: []packagesapp.Action{{Title: "Models",
			About: "Open llama.cpp settings and models", Verb: "open",
			Run: func(p *packagesapp.Page) tea.Cmd { return p.Kit.Open(llamacppapp.Screen, profile.Join(p.Profile, "")) }}}})
	}
	return out
}
