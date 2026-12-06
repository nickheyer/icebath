package githubcopilot

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	copilotcredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/credentials"
	providercli "github.com/nickheyer/icebath/v2/internal/provider/cli"
)

type signins struct{}

func registerCli(registry *providercli.Registry) {
	registry.Register(signins{})
}

// The GitHub device code sign-in auth add runs for Copilot
func (signins) SignIns() []credentials.SignIn {
	return []credentials.SignIn{copilotcredentials.SignIn}
}
