package config

import (
	secretsconfig "github.com/nickheyer/icebath/v2/internal/secrets/config"
	vaultconfig "github.com/nickheyer/icebath/v2/internal/vault/config"
)

// Name identifies the 1Password secret store, config section, and subcommand.
const Name = "onepassword"

var (
	Key        = secretsconfig.Section(Name)
	Enabled    = secretsconfig.Of(Name, secretsconfig.Enabled)
	Override   = secretsconfig.Of(Name, secretsconfig.Override)
	Timeout    = secretsconfig.Of(Name, secretsconfig.Timeout)
	TokenEnv   = Key + "." + TokenSetting
	References = Key + ".env"
	Account    = Key + ".account"
	Binary     = Key + ".binary_path"
	CacheTTL   = Key + ".cache_ttl_seconds"
)

// TokenSetting and DefaultTokenEnv identify the setting and fallback variable for the service account token.
const (
	TokenSetting    = "service_account_token_env"
	DefaultTokenEnv = "OP_SERVICE_ACCOUNT_TOKEN"
)

// Accounts is the picker kind registered for 1Password account settings.
const Accounts = "onepassword-account"

// Docs links to the 1Password CLI installation guide.
const Docs = "https://developer.1password.com/docs/cli/get-started/"

// Vault configuration keys for 1Password autofill.
var (
	VaultKey      = vaultconfig.Key + "." + Name
	VaultEnabled  = VaultKey + ".enabled"
	VaultAccount  = VaultKey + ".account"
	VaultBinary   = VaultKey + ".binary_path"
	VaultTokenEnv = VaultKey + ".service_account_token_env"
)
