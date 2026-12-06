package codexappserver

import (
	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	packagesapp "github.com/nickheyer/icebath/v2/internal/packages/app"
	codexappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

type programs struct{}

// Adds to the page of Codex in Programs the row that opens the Codex app, which runs it
func registerPrograms(registry *packagesapp.Registry) {
	registry.Register(programs{})
}

func (programs) Programs(*connect.Client) []packagesapp.Program {
	return []packagesapp.Program{{Name: codexappconfig.Name, Actions: []packagesapp.Action{{Title: "Codex app",
		About: "Open the Codex app, which has Codex do the agent's work for the providers you set to it", Verb: "open",
		Run: func(p *packagesapp.Page) tea.Cmd {
			return p.Kit.Open(codexappconfig.Screen, profile.Join(p.Profile, ""))
		}}}}}
}
