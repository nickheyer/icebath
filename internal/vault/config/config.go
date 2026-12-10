package config

const (
	Key = "vault"
	// Storage location for the vault key ("file" or "keychain").
	KeyStorage = Key + ".key_storage"
)

// Per-password-manager setting keys under vault.<name>.
const (
	Enabled = "enabled"
)

// Password manager setting key returned by Of.
func Of(source, setting string) string {
	return Key + "." + source + "." + setting
}
