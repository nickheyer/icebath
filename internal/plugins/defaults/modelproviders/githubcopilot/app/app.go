package app

import (
	"connectrpc.com/connect/v2"

	githubcopilotconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/config"
	copilotcredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/credentials"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
)

type connectors struct{}

func Register(registry *providerapp.Registry) {
	registry.Register(connectors{})
}

// Connectors returns the GitHub sign-in and local Copilot CLI connectors.
func (connectors) Connectors(conn *connect.Client) []providerapp.Connector {
	return []providerapp.Connector{providerapp.SignIns(conn, githubcopilotconfig.CopilotName, copilotcredentials.SignIn, copilotcredentials.Program)}
}
