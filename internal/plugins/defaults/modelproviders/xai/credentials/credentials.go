package credentials

import (
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	xaiconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/xai/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

func Register(registry *credentials.Registry) {
	registry.Register(oauth{})
	registry.Register(credentials.Keyed{Provider: xaiconfig.Name, Variables: []string{xaiconfig.APIKeyEnv}})
}

// Lacks reports whether xAI rejected the account due to exhausted resources or missing subscription permissions.
func (oauth) Lacks(account credentials.Account, failure *provider.APIError) bool {
	text := strings.ToLower(failure.Message)
	return account.Spec() == xaiconfig.Name && (strings.Contains(text, "out of available resources") || strings.Contains(text, "does not have permission"))
}
