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

// The OpenRouter sign-in auth add --type oauth runs, which gives the account an API key
func (signins) SignIns() []credentials.SignIn {
	return []credentials.SignIn{openroutercredentials.SignIn}
}
