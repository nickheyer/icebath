package app

import (
	"connectrpc.com/connect/v2"

	vertexconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/vertex/config"
	vertexcredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/vertex/credentials"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
)

type connectors struct{}

func Register(registry *providerapp.Registry) {
	registry.Register(connectors{})
}

// Connectors returns the Google service account key sign-in connector for Vertex.
func (connectors) Connectors(conn *connect.Client) []providerapp.Connector {
	return []providerapp.Connector{providerapp.SignIns(conn, vertexconfig.Name, vertexcredentials.ServiceAccount)}
}
