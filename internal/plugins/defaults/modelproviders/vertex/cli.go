package vertex

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	vertexconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/vertex/config"
	vertexcredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/vertex/credentials"
	providercli "github.com/nickheyer/icebath/v2/internal/provider/cli"
)

type signins struct{}

func registerCli(registry *providercli.Registry) {
	registry.Register(signins{})
}

// SignIns returns the Vertex service account key sign-in method and external ADC instructions.
func (signins) SignIns() []credentials.SignIn {
	way := vertexcredentials.ServiceAccount
	way.Elsewhere = "Authenticate to Vertex through Google. Run `gcloud auth application-default login`, or add a service account file with " +
		"`icebath auth add " + vertexconfig.Name + "`."
	return []credentials.SignIn{way}
}
