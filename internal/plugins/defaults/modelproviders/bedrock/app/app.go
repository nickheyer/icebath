package app

import (
	"connectrpc.com/connect/v2"

	bedrockconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/config"
	bedrockcredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/credentials"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
)

type connectors struct{}

func Register(registry *providerapp.Registry) {
	registry.Register(connectors{})
}

func (connectors) Connectors(conn *connect.Client) []providerapp.Connector {
	return []providerapp.Connector{providerapp.SignIns(conn, bedrockconfig.Name, bedrockcredentials.ScanAWS, bedrockcredentials.CredentialsFile)}
}
