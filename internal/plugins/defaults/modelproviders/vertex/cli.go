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

// The service account key auth add vertex takes. Vertex has no OAuth sign-in in icebath, so when auth add is asked for one, it explains
// how Google signs in outside icebath
func (signins) SignIns() []credentials.SignIn {
	way := vertexcredentials.ServiceAccount
	way.Elsewhere = "Vertex signs in through Google. Run `gcloud auth application-default login`, or add a service account file with " +
		"`icebath auth add " + vertexconfig.Name + "`."
	return []credentials.SignIn{way}
}
