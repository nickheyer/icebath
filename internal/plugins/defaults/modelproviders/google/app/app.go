package app

import (
	"connectrpc.com/connect/v2"

	googleconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/google/config"
	googlecredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/google/credentials"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
)

type connectors struct{}

func Register(registry *providerapp.Registry) {
	registry.Register(connectors{})
}

// Connectors returns the Code Assist, Antigravity, and Vertex AI sign-in connectors for Google.
func (connectors) Connectors(conn *connect.Client) []providerapp.Connector {
	return []providerapp.Connector{providerapp.SignIns(conn, googleconfig.Name,
		googlecredentials.CodeAssistSignIn,
		googlecredentials.AntigravitySignIn,
		googlecredentials.AntigravityBorrowed(),
		googlecredentials.VertexServiceAccount,
		googlecredentials.VertexIAM,
	)}
}
