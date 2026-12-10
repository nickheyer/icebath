package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	vaultconfig "github.com/nickheyer/icebath/v2/internal/vault/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    VaultKey,
		Parent: vaultconfig.Key,
		Title:  "Browser",
		About:  "Sign-ins saved in your own browser",
		Order:  30,
		Settings: []config.Setting{
			{Key: VaultEnabled, Title: "Accounts", About: "Use the sign-ins your own browser saved for autofill. Needs Profile on in /browser.",
				Help: "The browser fills in the password. Nothing is decrypted and the model never sees it.", Default: true, Custom: true},
		},
	}})
}
