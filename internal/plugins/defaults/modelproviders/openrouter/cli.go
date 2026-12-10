package openrouter

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	openroutercredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openrouter/credentials"
	providercli "github.com/nickheyer/icebath/v2/internal/provider/cli"
)

type signins struct{}

func registerCli(registry *providercli.Registry) {
	registry.Register(signins{})
}

// SignIns returns the OpenRouter OAuth sign-in flow used by auth add --type oauth.
func (signins) SignIns() []credentials.SignIn {
	return []credentials.SignIn{openroutercredentials.SignIn}
}
