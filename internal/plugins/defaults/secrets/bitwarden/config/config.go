package config

import (
	secretsconfig "github.com/nickheyer/icebath/v2/internal/secrets/config"
	vaultconfig "github.com/nickheyer/icebath/v2/internal/vault/config"
)

// Name is the Bitwarden store, config section, and subcommand name.
const Name = "bitwarden"

// Config keys of the store settings: secrets.<Name> and the settings under it.
const (
	Key            = secretsconfig.Key + "." + Name
	Enabled        = Key + "." + secretsconfig.Enabled
	Override       = Key + "." + secretsconfig.Override
	Timeout        = Key + "." + secretsconfig.Timeout
	TokenEnv       = Key + "." + TokenSetting
	AutoInstall    = Key + ".auto_install"
	CacheTTL       = Key + ".cache_ttl_seconds"
	ProjectID      = Key + ".project_id"
	ServerURL      = Key + ".server_url"
	Encrypted      = Key + ".encrypted_cache"
	EncryptedOn    = Encrypted + ".enabled"
	EncryptedStale = Encrypted + ".max_stale_seconds"
)

// EncryptedTitle is the UI and config section title for the offline secret cache.
const EncryptedTitle = "Offline copy"

// Setting key and default environment variable name for the Bitwarden access token.
const (
	TokenSetting    = "access_token_env"
	DefaultTokenEnv = "BWS_ACCESS_TOKEN"
)

// Environment variable read by bws for custom or regional Bitwarden server URLs.
const ServerURLEnv = "BWS_SERVER_URL"

// Config keys for Bitwarden Password Manager as a vault autofill source.
var (
	VaultKey     = vaultconfig.Key + "." + Name
	VaultEnabled = VaultKey + ".enabled"
	VaultBinary  = VaultKey + ".binary_path"
)
