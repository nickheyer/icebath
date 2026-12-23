package onepassword

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	onepasswordconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/onepassword/config"
	onepasswordsecrets "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/onepassword/secrets"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

type checks struct{}

// registerSecurity registers security checks for the configured 1Password CLI binaries.
func registerSecurity(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "onepassword.program", Title: "1Password CLI binary", Run: program}}
}

// program checks each enabled 1Password op binary (configured path or first match on PATH via onepasswordsecrets.Find)
// for unsafe permissions, since it receives the service account token and outputs secrets.
func program(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	var seen []string
	for _, use := range []struct{ on, path, key, what string }{
		{onepasswordconfig.Enabled, onepasswordconfig.Binary, "keys-", "1Password CLI binary for profile secrets"},
		{onepasswordconfig.VaultEnabled, onepasswordconfig.VaultBinary, "vault-", "1Password CLI binary for vault autofill"},
	} {
		if !cfg.GetBool(use.on) {
			continue
		}
		pinned := ""
		if raw := strings.TrimSpace(cfg.GetString(use.path)); raw != "" {
			pinned = cmp.Or(strings.TrimSpace(cfg.GetPath(use.path)), raw)
		}
		path := onepasswordsecrets.Find(pinned, cfg.Getenv("PATH"))
		if path == "" || slices.Contains(seen, path) {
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
