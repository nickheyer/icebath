package codexappserver

import (
	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	packagesapp "github.com/nickheyer/icebath/v2/internal/packages/app"
	codexappapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/app"
	codexappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
)

type programs struct{}

// Adds to the page of Codex in Programs the row that opens the Codex app, which runs it
func registerPrograms(registry *packagesapp.Registry) {
	registry.Register(programs{})
}

func (programs) Programs(*connect.Client) []packagesapp.Program {
	return []packagesapp.Program{{Name: codexappconfig.Name, Actions: []packagesapp.Action{{Title: codexappapp.PageTitle,
		About: "Open Codex app settings under OpenAI in Providers", Verb: "open",
		Run: func(p *packagesapp.Page) tea.Cmd {
			return p.Kit.Open(providerapp.Screen, profile.Join(p.Profile, providerapp.PageOf+"openai:"+codexappapp.PageTitle))
		}}}}}
}
