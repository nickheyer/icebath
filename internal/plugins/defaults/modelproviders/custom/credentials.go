package custom

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	customconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/custom/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

type source struct{}

func registerCredentials(registry *credentials.Registry) {
	registry.Register(source{})
}

// API key of the account, otherwise of the variable the endpoint names
func (source) Credential(account credentials.Account) (credentials.Credential, bool) {
	if account.Spec() != customconfig.Name {
		return credentials.Credential{}, false
	}
	return account.Lookup(providerconfig.APIKeyField, account.Provider.Spec.KeyEnv...)
}
