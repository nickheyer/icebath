package bitwarden

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	bitwardenconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/bitwarden/config"
	bitwardensecrets "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/bitwarden/secrets"
	bitwardenvault "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/bitwarden/vault"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

type checks struct {
	// store finds the bws program that reads a profile's secrets.
	store *bitwardensecrets.Store
}

// registerSecurity registers Bitwarden security checks for unencrypted transport and writable programs.
func registerSecurity(registry *security.Registry, store *bitwardensecrets.Store) {
	registry.Register(checks{store: store})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "bitwarden.reach", Title: "How Bitwarden is reached", Run: c.reach}}
}

// reach checks whether Bitwarden uses cleartext HTTP, with the server in settings or the BWS_SERVER_URL bws reads when settings name
// none, or resolves to a writable program (bws for profile secrets and bw for vault autofill, using either the configured path or the
// program found on PATH or among installed tools).
func (c checks) reach(ctx context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	server := strings.TrimSpace(cfg.GetString(bitwardenconfig.ServerURL))
	fix := "Set " + bitwardenconfig.ServerURL + " to an https:// URL with /settings, or set up Bitwarden again from your icebath client."
	if server == "" && c.store != nil {
		server = strings.TrimSpace(c.store.Host().Existing(cfg)[bitwardenconfig.ServerURLEnv])
		fix = "Set " + bitwardenconfig.ServerURLEnv + " in your keys file to an https:// URL, or set " + bitwardenconfig.ServerURL +
			" to one with /settings."
	}
	if cfg.GetBool(bitwardenconfig.Enabled) && server != "" && security.Cleartext(server) {
		out = append(out, security.Finding{Key: "server", Severity: security.High, Title: "Bitwarden uses unencrypted HTTP",
			About: "The Bitwarden server bws reaches, " + security.Shown(server) + ", uses plain HTTP on a remote host, exposing the " +
				"access token and secrets in transit.",
			Fix: fix})
	}
	if cfg.GetBool(bitwardenconfig.Enabled) && c.store != nil {
		if program := c.store.Find(ctx, cfg, false); program != "" {
			found, err := security.Swappable(program, "bws-", "the bws program that reads this profile's secrets")
			if err != nil {
				return nil, err
			}
			out = append(out, found...)
		}
	}
	if cfg.GetBool(bitwardenconfig.VaultEnabled) {
		if program := bitwardenvault.Binary(cfg); program != "" {
			found, err := security.Swappable(program, "bw-", "the bw program run by the vault")
			if err != nil {
				return nil, err
			}
			out = append(out, found...)
		}
	}
	return out, nil
}
