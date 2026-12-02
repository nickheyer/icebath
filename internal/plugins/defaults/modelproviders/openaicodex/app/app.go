package app

import (
	"connectrpc.com/connect/v2"

	openaicodexconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openaicodex/config"
	codexcredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openaicodex/credentials"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
)

type connectors struct{}

func Register(registry *providerapp.Registry) {
	registry.Register(connectors{})
}

// The ChatGPT sign-in of a Codex account, its own or the one Codex CLI keeps on this computer
func (connectors) Connectors(conn *connect.Client) []providerapp.Connector {
	return []providerapp.Connector{providerapp.SignIns(conn, openaicodexconfig.Name, codexcredentials.SignIn, codexcredentials.Borrowed)}
}
