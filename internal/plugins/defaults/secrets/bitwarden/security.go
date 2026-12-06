package bitwarden

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	bitwardenconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type checks struct{}

// What makes Bitwarden unsafe as a store of keys and accounts: a server reached unencrypted, and a program others can change
func registerSecurity(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "bitwarden.reach", Title: "How Bitwarden is reached", Run: reach}}
}

// Whether the access token and the secrets of Bitwarden cross a network unencrypted, and whether others can change the bw program the vault
// hands the master password to
func reach(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	server := strings.TrimSpace(cfg.GetString(bitwardenconfig.ServerURL))
	if cfg.GetBool(bitwardenconfig.Enabled) && server != "" && security.Cleartext(server) {
		out = append(out, security.Finding{Key: "server", Severity: security.High, Title: "Bitwarden is reached unencrypted",
			About: "Its server, " + security.Shown(server) + ", is plain HTTP on another computer, so the access token and every secret " +
				"it sends cross the network where others on it read them.",
			Fix: "Give Server an address that starts with https in /secrets."})
	}
	if program := fsx.ExpandHome(strings.TrimSpace(cfg.GetString(bitwardenconfig.VaultBinary))); cfg.GetBool(bitwardenconfig.VaultEnabled) &&
		program != "" && fsx.IsFile(program) {
		found, err := security.Swappable(program, "bw-", "the bw program the vault runs")
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
	}
	return out, nil
}
