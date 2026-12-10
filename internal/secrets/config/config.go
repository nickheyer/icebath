package config

const (
	Key = "secrets"
	// Sources sets the priority order for querying secret stores before remaining stores.
	Sources = Key + ".sources"
	// Preserve prevents secret stores from overwriting variables that are already set.
	Preserve = Key + ".preserve_existing"
	// ProfileAlias maps profile-suffixed secrets (e.g., OPENAI_API_KEY_WORK) to their base names.
	ProfileAlias = Key + ".profile_alias"
)

// Per-store setting names under secrets.<name>.
const (
	Enabled  = "enabled"
	Override = "override_existing"
	Timeout  = "timeout_seconds"
	// Env maps variable names to store references for mapped stores.
	Env = "env"
)

// Section returns the config section key for a store.
func Section(name string) string {
	return Key + "." + name
}

// Of(source, setting) returns the config key for a store setting.
func Of(source, setting string) string {
	return Section(source) + "." + setting
}
