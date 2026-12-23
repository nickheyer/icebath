package terminal

import (
	"cmp"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	onepasswordconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/onepassword/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

// registrant gives the command host the 1Password vault token variable, which the commands the agent runs never inherit.
type registrant struct{}

func Register(registry *terminal.Registry) {
	registry.Register(registrant{})
}

func (registrant) Backends() []terminal.Backend { return nil }

// Withholds returns the vault service account token variable so the commands the agent runs cannot read it. The secret store token
// is withheld by the secrets host.
func (registrant) Withholds(cfg *config.Config) []string {
	return []string{cmp.Or(strings.TrimSpace(cfg.GetString(onepasswordconfig.VaultTokenEnv)), onepasswordconfig.DefaultTokenEnv)}
}
