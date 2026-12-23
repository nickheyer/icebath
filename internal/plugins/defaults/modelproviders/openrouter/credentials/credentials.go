package credentials

import (
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	openrouterconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/openrouter/config"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

// keyPrefix is the required prefix for OpenRouter API keys.
const keyPrefix = "sk-or-"

// openAIKey is checked as a fallback for OpenAI-SDK-compatible setups holding an sk-or- key.
const openAIKey = "OPENAI_API_KEY"

// source resolves OpenRouter credentials from account fields, OPENROUTER_API_KEY, or OPENAI_API_KEY (matching sk-or-).
type source struct {
	warned sync.Map
}

func Register(registry *credentials.Registry) {
	registry.Register(&source{})
}

func (s *source) Credential(account credentials.Account) (credentials.Credential, bool) {
	if account.Spec() != openrouterconfig.Name {
		return credentials.Credential{}, false
	}
	if credential, ok := account.Lookup(providerconfig.APIKeyField); ok {
		return credential, true
	}
	for _, variable := range []string{openrouterconfig.APIKeyEnv, openAIKey} {
		credential, ok := account.Lookup("", variable)
		if !ok {
			continue
		}
		if strings.HasPrefix(credential.APIKey, keyPrefix) {
			return credential, true
		}
		if _, seen := s.warned.LoadOrStore(variable, true); !seen && variable == openrouterconfig.APIKeyEnv {
			log.Warn().Msgf("Ignoring %s for provider %q: value does not match the expected key prefix (%s). Falling back to the next "+
				"credential source. Fix or remove the malformed key to silence this warning.", variable, openrouterconfig.Name, keyPrefix)
		}
	}
	return credentials.Credential{}, false
}

// SignIns returns the sign-in flows for OpenRouter accounts.
func (*source) SignIns() []credentials.SignIn {
	return []credentials.SignIn{SignIn}
}
