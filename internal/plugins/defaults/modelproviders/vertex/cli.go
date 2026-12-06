package vertex

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	vertexcredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/vertex/credentials"
	providercli "github.com/nickheyer/icebath/v2/internal/provider/cli"
)

type signins struct{}

func registerCli(registry *providercli.Registry) {
	registry.Register(signins{})
}

// The service account key auth add vertex takes
func (signins) SignIns() []credentials.SignIn {
	return []credentials.SignIn{vertexcredentials.ServiceAccount}
}
