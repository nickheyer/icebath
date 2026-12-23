package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	vaultconfig "github.com/lotekrelay/icebath/v2/internal/vault/config"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/vault/v1/vaultv1connect"
)

func Register(cfg *config.Config) {
	domain := &config.Domain{
		Domain:   "vault",
		Service:  vaultv1connect.VaultServiceName,
		RPCs:     []string{"List", "SetSource"},
		Resource: "browser",
		Label:    "Vault",
	}
	cfg.Register(config.Sections{{
		Key:    VaultKey,
		Parent: vaultconfig.Key,
		Title:  "Browser",
		About:  "Sign-ins saved in your own browser",
		Order:  30,
		Domain: domain,
		Settings: []config.Setting{
			{Key: VaultEnabled, Title: "Accounts", About: "Use saved browser credentials for autofill. Requires the Profile setting to be on.",
				Help: "The browser fills in the password. Nothing is decrypted and the model never sees it.", Default: true, Custom: true,
				Domain: domain.Clone()},
		},
	}})
}
