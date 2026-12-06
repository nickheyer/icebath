package onepassword

import (
	"context"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	onepasswordconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/onepassword/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type checks struct{}

// Whether others can change the op program that 1Password's keys and accounts pass through
func registerSecurity(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "onepassword.program", Title: "The program of 1Password", Run: program}}
}

// The op programs the settings name, for the keys of the profile and for the accounts of the vault, each checked for others who could change
// it: it is handed the service account token and prints every secret
func program(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	var seen []string
	for _, use := range []struct{ on, path, key, what string }{
		{onepasswordconfig.Enabled, onepasswordconfig.Binary, "keys-", "the op program that reads the keys of the profile"},
		{onepasswordconfig.VaultEnabled, onepasswordconfig.VaultBinary, "vault-", "the op program the vault runs"},
	} {
		path := fsx.ExpandHome(strings.TrimSpace(cfg.GetString(use.path)))
		if !cfg.GetBool(use.on) || path == "" || !fsx.IsFile(path) || slices.Contains(seen, path) {
			continue
		}
		seen = append(seen, path)
		found, err := security.Swappable(path, use.key, use.what)
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
	}
	return out, nil
}
