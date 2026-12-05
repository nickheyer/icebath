package config

import "github.com/nickheyer/icebath/v2/internal/config"

// Registers the settings every profile has for its stores. A change to any setting of the stores fetches them again at once, so none waits
// for icebath to start again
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
				Ordered: true, Custom: true},
			{Key: Preserve, Title: "Protected variables", About: "Variables secret stores cannot override when already set in the shell or keys file.",
				Default: []string{}, Entry: &config.Entry{Noun: "variable"}},
			{Key: ProfileAlias, Title: "Aliases", About: "Use profile-specific secrets as aliases for their base names.",
				Help: "In a profile named work, OPENAI_API_KEY_WORK supplies the value of OPENAI_API_KEY if OPENAI_API_KEY is unset.", Default: true},
		},
	}})
}
