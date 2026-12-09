package app

import (
	"connectrpc.com/connect/v2"

	minimaxconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/minimax/config"
	minimaxcredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/minimax/credentials"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
)

type connectors struct{}

func Register(registry *providerapp.Registry) {
	registry.Register(connectors{})
}

// Connectors returns the sign-ins for a MiniMax OAuth account at the global portal and at the China portal
func (connectors) Connectors(conn *connect.Client) []providerapp.Connector {
	return []providerapp.Connector{providerapp.SignIns(conn, minimaxconfig.OAuthName, minimaxcredentials.SignIn, minimaxcredentials.SignInCN)}
}
