package llamacpp

import (
	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	packagesapp "github.com/nickheyer/icebath/v2/internal/packages/app"
	llamacppapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/app"
	llamacppconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	llamacpppackages "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/packages"
	"github.com/nickheyer/icebath/v2/internal/profile"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
)

type programs struct{}

// Register adds a row on each llama.cpp backend package in Programs to open the llama.cpp provider subpage.
func registerPrograms(registry *packagesapp.Registry) {
	registry.Register(programs{})
}

func (programs) Programs(*connect.Client) []packagesapp.Program {
	var out []packagesapp.Program
	for _, b := range llamacpppackages.Backends {
		out = append(out, packagesapp.Program{Name: b.Package, Actions: []packagesapp.Action{{Title: "Models & engine",
			About: "Open llama.cpp settings and models", Verb: "open",
			Run: func(p *packagesapp.Page) tea.Cmd {
				return p.Kit.Open(providerapp.Screen, profile.Join(p.Profile, providerapp.PageOf+llamacppconfig.Name+":"+llamacppapp.PageTitle))
			}}}})
	}
	return out
}
