package app

import (
	"connectrpc.com/connect/v2"

	anthropicconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/anthropic/config"
	anthropiccredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/anthropic/credentials"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
)

type connectors struct{}

func Register(registry *providerapp.Registry) {
	registry.Register(connectors{})
}

// Connectors returns the non-API-key sign-in connectors for Anthropic.
func (connectors) Connectors(conn *connect.Client) []providerapp.Connector {
	return []providerapp.Connector{providerapp.SignIns(conn, anthropicconfig.Name,
		anthropiccredentials.Subscription, anthropiccredentials.Pasted, anthropiccredentials.ClaudeCode)}
}
