package app

import (
	"connectrpc.com/connect/v2"

	alibabaconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/config"
	alibabacredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/credentials"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
)

type connectors struct{}

func Register(registry *providerapp.Registry) {
	registry.Register(connectors{})
}

// Connectors exposes Coding Plan, Token Plan, Qwen OAuth, and Qwen CLI sign-in flows for Alibaba Cloud.
func (connectors) Connectors(conn *connect.Client) []providerapp.Connector {
	return []providerapp.Connector{providerapp.SignIns(conn, alibabaconfig.Name,
		alibabacredentials.CodingPlan, alibabacredentials.TokenPlan, alibabacredentials.QwenOAuth, alibabacredentials.QwenCLI)}
}
