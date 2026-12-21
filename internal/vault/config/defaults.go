package config

import "github.com/nickheyer/icebath/v2/internal/config"

// Register adds vault configuration settings. Key storage changes through key migration in /vault or the CLI.
func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Autofill vault",
		About: "Saved accounts and payment cards",
		Group: config.GroupSecrets,
		Order: 20,
		Settings: []config.Setting{
			{Key: KeyStorage, Title: "Key", About: "Storage location for the vault encryption key.", Default: "file",
				Options: config.Options(
					config.Option{Value: "file", Title: "File", About: "Key file beside the vault in the profile folder"},
					config.Option{Value: "keychain", Title: "Keychain"},
				), Custom: true,
				Domain: &config.Domain{
					Domain:  "vault",
					Service: "icebath.vault.v1.VaultService",
					RPCs:    []string{"List", "MoveKey"},
					Label:   "Autofill vault",
				}},
		},
	}})
}
