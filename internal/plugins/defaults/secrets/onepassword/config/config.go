package config

import (
	secretsconfig "github.com/lotekrelay/icebath/v2/internal/secrets/config"
	vaultconfig "github.com/lotekrelay/icebath/v2/internal/vault/config"
)

// Name identifies the 1Password secret store and its config section.
const Name = "onepassword"

// Config keys of the store settings: secrets.<Name> and the settings under it.
const (
	Key        = secretsconfig.Key + "." + Name
	Enabled    = Key + "." + secretsconfig.Enabled
	Override   = Key + "." + secretsconfig.Override
	Timeout    = Key + "." + secretsconfig.Timeout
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

// Docs links to the guide to installing op, the 1Password CLI, and signing it in.
const Docs = "https://developer.1password.com/docs/cli/get-started/"

// TokenHelp says where to make a service account token.
const TokenHelp = "A service account token, made at 1Password.com under Developer › Service accounts."

// Vault configuration keys for 1Password autofill.
var (
	VaultKey      = vaultconfig.Key + "." + Name
	VaultEnabled  = VaultKey + ".enabled"
	VaultAccount  = VaultKey + ".account"
	VaultBinary   = VaultKey + ".binary_path"
	VaultTokenEnv = VaultKey + ".service_account_token_env"
)
