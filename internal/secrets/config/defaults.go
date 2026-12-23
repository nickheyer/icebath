package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/secrets/v1/secretsv1connect"
)

// Register adds secret store settings to cfg.
func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Secret stores",
		About: "Load API keys from Bitwarden, 1Password or a command",
		Group: config.GroupSecrets,
		Order: 10,
		Settings: []config.Setting{
			{Key: Sources, Title: "Order", About: "Priority order for secret stores.",
				Help: "The first store with a value takes precedence. Unlisted stores are tried afterward in their default order.", Default: []string{}, Empty: true,
				Ordered: true, Custom: true,
				Domain: &config.Domain{
					Domain:  "secrets",
					Service: secretsv1connect.SecretServiceName,
					RPCs:    []string{"Sources", "Reorder"},
					Label:   "Secret stores",
				}},
			{Key: Preserve, Title: "Protected variables", About: "Variables secret stores cannot override when already set in the shell or keys file.",
				Default: []string{}, Entry: &config.Entry{Noun: "variable"}},
			{Key: ProfileAlias, Title: "Aliases", About: "Use profile-specific secrets as aliases for their base names.",
				Help: "In a profile named work, ACME_API_KEY_WORK supplies the value of ACME_API_KEY if ACME_API_KEY is unset.", Default: true},
		},
	}})
}
