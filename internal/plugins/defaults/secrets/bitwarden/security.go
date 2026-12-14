package bitwarden

import (
	"cmp"
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	bitwardenconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/config"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type checks struct{}

// registerSecurity registers Bitwarden security checks for unencrypted transport and writable CLI binaries.
func registerSecurity(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "bitwarden.reach", Title: "How Bitwarden is reached", Run: reach}}
}

// reach checks whether Bitwarden transmits tokens/secrets over cleartext HTTP or executes a writable bw binary.
func reach(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	server := strings.TrimSpace(cfg.GetString(bitwardenconfig.ServerURL))
	if cfg.GetBool(bitwardenconfig.Enabled) && server != "" && security.Cleartext(server) {
		out = append(out, security.Finding{Key: "server", Severity: security.High, Title: "Bitwarden uses unencrypted HTTP",
			About: "The configured Bitwarden server, " + security.Shown(server) + ", uses plain HTTP on a remote host, exposing the " +
				"access token and secrets in transit.",
			Fix: "Set Server to an https:// URL in /secrets."})
	}
	if raw := strings.TrimSpace(cfg.GetString(bitwardenconfig.VaultBinary)); cfg.GetBool(bitwardenconfig.VaultEnabled) && raw != "" {
		program := cmp.Or(strings.TrimSpace(cfg.GetPath(bitwardenconfig.VaultBinary)), fsx.ExpandHome(raw))
		if !strings.ContainsAny(program, `/\`) {
			program = secrets.Which(program, cfg.Getenv("PATH"))
		}
		if program != "" && fsx.IsFile(program) {
			found, err := security.Swappable(program, "bw-", "the bw CLI run by the vault")
			if err != nil {
				return nil, err
			}
			out = append(out, found...)
		}
	}
	return out, nil
}
