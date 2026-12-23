package config

import secretsconfig "github.com/lotekrelay/icebath/v2/internal/secrets/config"

// Name identifies the command secret store and its configuration section.
const Name = "command"

// Config keys of the store settings: secrets.<Name> and the settings under it.
const (
	Key      = secretsconfig.Key + "." + Name
	Enabled  = Key + "." + secretsconfig.Enabled
	Override = Key + "." + secretsconfig.Override
	Timeout  = Key + "." + secretsconfig.Timeout
	Command  = Key + ".command"
	Helper   = Key + ".helper_timeout_seconds"
)
