package app

import (
	"connectrpc.com/connect/v2"

	azurefoundryconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/config"
	azurefoundrycredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/credentials"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
)

type connectors struct{}

func Register(registry *providerapp.Registry) {
	registry.Register(connectors{})
}

// Connectors returns the Microsoft Entra ID connector for Azure Foundry.
func (connectors) Connectors(conn *connect.Client) []providerapp.Connector {
	return []providerapp.Connector{providerapp.SignIns(conn, azurefoundryconfig.Name, azurefoundrycredentials.Entra)}
}
