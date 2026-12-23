package custom

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	customconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/custom/config"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

type source struct{}

func registerCredentials(registry *credentials.Registry) {
	registry.Register(source{})
}

// Credential resolves the account's saved API key or falls back to the configured environment variable.
func (source) Credential(account credentials.Account) (credentials.Credential, bool) {
	if account.Spec() != customconfig.Name {
		return credentials.Credential{}, false
	}
	return account.Lookup(providerconfig.APIKeyField, account.Provider.Spec.KeyEnv...)
}
