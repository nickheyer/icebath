package config

import secretsconfig "github.com/nickheyer/icebath/v2/internal/secrets/config"

// Name identifies the command secret store and its configuration section.
const Name = "command"

var (
	Key      = secretsconfig.Section(Name)
	Enabled  = secretsconfig.Of(Name, secretsconfig.Enabled)
	Override = secretsconfig.Of(Name, secretsconfig.Override)
	Timeout  = secretsconfig.Of(Name, secretsconfig.Timeout)
	Command  = Key + ".command"
	Helper   = Key + ".helper_timeout_seconds"
)
