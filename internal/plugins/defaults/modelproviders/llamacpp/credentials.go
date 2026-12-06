package llamacpp

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	llamacppconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

// Variable a llama.cpp server a user runs reads its key from, which icebath reads it from as well
const keyEnv = "LLAMA_API_KEY"

type source struct {
	engine *engine.Engine
}

func registerCredentials(registry *credentials.Registry, e *engine.Engine) {
	registry.Register(source{engine: e})
}

// The key and address of icebath's own server for a provider at its address, the key a user gave for a server of their own otherwise;
// none for a server of their own that takes requests without one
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
