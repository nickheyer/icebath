package app

import (
	"connectrpc.com/connect/v2"

	openaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/config"
	openaicredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/credentials"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
)

type connectors struct{}

// Register registers interactive sign-in connectors for the unified openai provider.
func Register(registry *providerapp.Registry) {
	registry.Register(connectors{})
}

func (connectors) Connectors(conn *connect.Client) []providerapp.Connector {
	return []providerapp.Connector{providerapp.SignIns(conn, openaiconfig.Name, openaicredentials.SignIn(), openaicredentials.Borrowed)}
}
