package app

import (
	"connectrpc.com/connect/v2"

	geminicliconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/geminicli/config"
	geminiclicredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/geminicli/credentials"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
)

type connectors struct{}

func Register(registry *providerapp.Registry) {
	registry.Register(connectors{})
}

// The Google sign-in of a Gemini CLI account, icebath's own or the one Gemini CLI keeps on this computer
func (connectors) Connectors(conn *connect.Client) []providerapp.Connector {
	return []providerapp.Connector{providerapp.SignIns(conn, geminicliconfig.Name, geminiclicredentials.SignIn, geminiclicredentials.Borrowed)}
}
