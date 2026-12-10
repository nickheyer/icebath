package app

import (
	"connectrpc.com/connect/v2"

	openrouterconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openrouter/config"
	openroutercredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openrouter/credentials"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
)

type connectors struct{}

func Register(registry *providerapp.Registry) {
	registry.Register(connectors{})
}

// Connectors exposes the OpenRouter OAuth sign-in flow.
func (connectors) Connectors(conn *connect.Client) []providerapp.Connector {
	return []providerapp.Connector{providerapp.SignIns(conn, openrouterconfig.Name, openroutercredentials.SignIn)}
}
