package config

import vaultconfig "github.com/nickheyer/icebath/v2/internal/vault/config"

// The sign-ins saved in the user's own browser as a source of website accounts for the vault
const (
	VaultKey     = vaultconfig.Key + ".browser"
	VaultEnabled = VaultKey + ".enabled"
)
