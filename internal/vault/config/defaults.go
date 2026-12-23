package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/vault/v1/vaultv1connect"
)

// Register adds vault configuration settings. Key storage changes through key migration in /vault or VaultService.MoveKey.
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
					Service: vaultv1connect.VaultServiceName,
					RPCs:    []string{"List", "MoveKey"},
					Label:   "Autofill vault",
				}},
		},
	}})
}
