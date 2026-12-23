package config

import (
	secretsconfig "github.com/lotekrelay/icebath/v2/internal/secrets/config"
	vaultconfig "github.com/lotekrelay/icebath/v2/internal/vault/config"
)

// Name is the Bitwarden store and its config section name.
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

// EncryptedTitle is the title of the offline secret cache section.
const EncryptedTitle = "Offline copy"

// Setting key and default environment variable name for the Bitwarden access token.
const (
	TokenSetting    = "access_token_env"
	DefaultTokenEnv = "BWS_ACCESS_TOKEN"
)

// ServerURLEnv is the variable bws reads the server URL from when the store sets none, such as from the profile's keys file.
const ServerURLEnv = "BWS_SERVER_URL"

// TokenHelp says where to make an access token and what it looks like.
const TokenHelp = "A machine account access token, created in the Bitwarden web app under Secrets Manager › Machine accounts › " +
	"Access tokens. Bitwarden shows it once, and it starts with 0."

// Config keys for Bitwarden Password Manager as a vault autofill source.
var (
	VaultKey     = vaultconfig.Key + "." + Name
	VaultEnabled = VaultKey + ".enabled"
	VaultBinary  = VaultKey + ".binary_path"
)
