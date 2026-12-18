package google

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	googleconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/google/config"
	googlecredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/google/credentials"
	providercli "github.com/nickheyer/icebath/v2/internal/provider/cli"
)

type signins struct{}

func registerCli(registry *providercli.Registry) {
	registry.Register(signins{})
}

// SignIns returns the sign-in methods for Google accounts (Code Assist, Antigravity, and Vertex AI).
func (signins) SignIns() []credentials.SignIn {
	sa := googlecredentials.VertexServiceAccount
	sa.Elsewhere = "Authenticate to Vertex AI through Google Cloud. Run `gcloud auth application-default login`, or add a service account key with " +
		"`icebath auth add " + googleconfig.Name + "`."
	return []credentials.SignIn{
		googlecredentials.CodeAssistSignIn,
		googlecredentials.AntigravitySignIn,
		googlecredentials.AntigravityBorrowed(),
		sa,
		googlecredentials.VertexIAM,
	}
}
