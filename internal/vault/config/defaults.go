package config

import "github.com/nickheyer/icebath/v2/internal/config"

// Registers the settings of the vault. Where its key is changes only by moving the key, which the page of the vault and icebath vault key
// move do, the setting following where the key is
func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Autofill vault",
		About: "Saved accounts and cards for browser autofill",
		Group: config.GroupSecrets,
		Order: 20,
		Settings: []config.Setting{
			{Key: KeyStorage, Title: "Key", About: "Storage location for the vault encryption key.", Default: "file",
				Options: config.Options(
					config.Option{Value: "file", Title: "File", About: "Key file beside the vault in the profile folder"},
					config.Option{Value: "keychain", Title: "Keychain"},
				), Custom: true},
		},
	}})
}
