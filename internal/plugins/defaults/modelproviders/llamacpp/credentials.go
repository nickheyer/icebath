package llamacpp

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	llamacppconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

// Environment variable for an external llama.cpp server API key.
const keyEnv = "LLAMA_API_KEY"

type source struct {
	engine *engine.Engine
}

func registerCredentials(registry *credentials.Registry, e *engine.Engine) {
	registry.Register(source{engine: e})
}

// Credential returns the managed server address and key for icebath's llama.cpp server, or looks up the user-configured key for external servers.
func (s source) Credential(account credentials.Account) (credentials.Credential, bool) {
	if account.Spec() != llamacppconfig.Name {
		return credentials.Credential{}, false
	}
	base := account.Provider.Spec.BaseURL
	if base == "" || s.engine.Managed(base) {
		address, key := s.engine.Address()
		if key == "" {
			return credentials.Credential{}, false
		}
		return credentials.Credential{APIKey: key, BaseURL: address, Origin: credentials.Unneeded}, true
	}
	return account.Lookup(providerconfig.APIKeyField, keyEnv)
}
