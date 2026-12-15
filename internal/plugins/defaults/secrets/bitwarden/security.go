package bitwarden

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	bitwardenconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/config"
	bitwardensecrets "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/secrets"
	bitwardenvault "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/vault"
	"github.com/nickheyer/icebath/v2/internal/security"
)

type checks struct {
	// store finds the bws program that reads a profile's secrets.
	store *bitwardensecrets.Store
}

// registerSecurity registers Bitwarden security checks for unencrypted transport and writable CLI binaries.
func registerSecurity(registry *security.Registry, store *bitwardensecrets.Store) {
	registry.Register(checks{store: store})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "bitwarden.reach", Title: "How Bitwarden is reached", Run: c.reach}}
}

// reach checks whether Bitwarden uses cleartext HTTP or resolves to a writable binary (bws for profile secrets and bw for vault
// autofill, using either the configured path or the binary found on PATH or among installed tools).
func (c checks) reach(ctx context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	server := strings.TrimSpace(cfg.GetString(bitwardenconfig.ServerURL))
	if cfg.GetBool(bitwardenconfig.Enabled) && server != "" && security.Cleartext(server) {
		out = append(out, security.Finding{Key: "server", Severity: security.High, Title: "Bitwarden uses unencrypted HTTP",
			About: "The configured Bitwarden server, " + security.Shown(server) + ", uses plain HTTP on a remote host, exposing the " +
				"access token and secrets in transit.",
			Fix: "Set Server to an https:// URL in /secrets."})
	}
	if cfg.GetBool(bitwardenconfig.Enabled) && c.store != nil {
		if program := c.store.Find(ctx, cfg, false); program != "" {
			found, err := security.Swappable(program, "bws-", "the bws CLI that reads this profile's secrets")
			if err != nil {
				return nil, err
			}
			out = append(out, found...)
		}
	}
	if cfg.GetBool(bitwardenconfig.VaultEnabled) {
		if program := bitwardenvault.Binary(cfg); program != "" {
			found, err := security.Swappable(program, "bw-", "the bw CLI run by the vault")
			if err != nil {
				return nil, err
			}
			out = append(out, found...)
		}
	}
	return out, nil
}
