package config

const (
	Key = "credentials"
	// Allow providers to reuse sign-ins stored by external programs when no dedicated account is configured.
	AdoptExternal = Key + ".adopt_external"
)
