package app

import (
	"connectrpc.com/connect/v2"

	qwenoauthconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/qwenoauth/config"
	qwencredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/qwenoauth/credentials"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
)

type connectors struct{}

func Register(registry *providerapp.Registry) {
	registry.Register(connectors{})
}

// Connectors exposes the Qwen OAuth and Qwen CLI sign-in flows.
func (connectors) Connectors(conn *connect.Client) []providerapp.Connector {
	return []providerapp.Connector{providerapp.SignIns(conn, qwenoauthconfig.Name, qwencredentials.SignIn, qwencredentials.QwenCLI)}
}
