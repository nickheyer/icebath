package credentials

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	xaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/xai/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

func Register(registry *credentials.Registry) {
	registry.Register(oauth{})
	registry.Register(credentials.Keyed{Provider: xaiconfig.Name, Variables: []string{xaiconfig.APIKeyEnv}})
}

// Lacks reports whether xAI refused an account for lack of resources or permission, which xAI says when the account's subscription
// doesn't include them. It answers for every xAI account, signed in or keyed, as no renewal changes a subscription
func (oauth) Lacks(account credentials.Account, failure *provider.APIError) bool {
	text := strings.ToLower(failure.Message)
	return account.Spec() == xaiconfig.Name && (strings.Contains(text, "out of available resources") || strings.Contains(text, "does not have permission"))
}
