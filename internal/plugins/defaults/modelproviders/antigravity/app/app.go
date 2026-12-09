package app

import (
	"connectrpc.com/connect/v2"

	antigravityconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/antigravity/config"
	antigravitycredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/antigravity/credentials"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
)

type connectors struct{}

func Register(registry *providerapp.Registry) {
	registry.Register(connectors{})
}

// Connectors returns the Google sign-in for an Antigravity account: icebath's own sign-in, or the sign-in that Antigravity keeps on this
// computer
func (connectors) Connectors(conn *connect.Client) []providerapp.Connector {
	return []providerapp.Connector{providerapp.SignIns(conn, antigravityconfig.Name, antigravitycredentials.SignIn, antigravitycredentials.Borrowed)}
}
