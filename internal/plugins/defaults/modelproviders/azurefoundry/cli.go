package azurefoundry

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	azurefoundrycredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/credentials"
	providercli "github.com/nickheyer/icebath/v2/internal/provider/cli"
)

type signins struct{}

func registerCli(registry *providercli.Registry) {
	registry.Register(signins{})
}

// SignIns registers the Microsoft Entra ID sign-in flow for auth add azure-foundry --type oauth.
func (signins) SignIns() []credentials.SignIn {
	return []credentials.SignIn{azurefoundrycredentials.Entra}
}
