package onepassword

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	onepasswordconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/onepassword/config"
	onepasswordsecrets "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/onepassword/secrets"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type checks struct{}

// registerSecurity registers security checks for the configured 1Password CLI binaries.
func registerSecurity(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "onepassword.program", Title: "1Password CLI binary", Run: program}}
}

// program checks configured op binaries for unsafe permissions, because they receive the service account token and print secrets.
func program(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	var seen []string
	for _, use := range []struct{ on, path, key, what string }{
		{onepasswordconfig.Enabled, onepasswordconfig.Binary, "keys-", "1Password CLI binary for profile secrets"},
		{onepasswordconfig.VaultEnabled, onepasswordconfig.VaultBinary, "vault-", "1Password CLI binary for vault autofill"},
	} {
		raw := strings.TrimSpace(cfg.GetString(use.path))
		if !cfg.GetBool(use.on) || raw == "" {
			continue
		}
		pinned := cmp.Or(strings.TrimSpace(cfg.GetPath(use.path)), fsx.ExpandHome(raw))
		path := pinned
		if !strings.ContainsAny(pinned, `/\`) {
			path = onepasswordsecrets.Find(pinned, cfg.Getenv("PATH"))
		}
		if path == "" || !fsx.IsFile(path) || slices.Contains(seen, path) {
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
