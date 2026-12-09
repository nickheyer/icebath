package terminal

import (
	"cmp"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	onepasswordconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/onepassword/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
)

// 1Password as the terminal host reads it: no backends of its own, the token its vault accounts sign in with kept from every command
type registrant struct{}

func Register(registry *terminal.Registry) {
	registry.Register(registrant{})
}

func (registrant) Backends() []terminal.Backend { return nil }

// Variable of the service account token the 1Password accounts of the vault sign in with for the profile, which no command gets. The
// token of the 1Password secret store is the secrets host's to declare
func (registrant) Withholds(cfg *config.Config) []string {
	return []string{cmp.Or(strings.TrimSpace(cfg.GetString(onepasswordconfig.VaultTokenEnv)), onepasswordconfig.DefaultTokenEnv)}
}
