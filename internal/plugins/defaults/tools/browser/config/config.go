package config

import vaultconfig "github.com/lotekrelay/icebath/v2/internal/vault/config"

// Vault config keys for browser autofill credentials.
const (
	VaultKey     = vaultconfig.Key + ".browser"
	VaultEnabled = VaultKey + ".enabled"
)
