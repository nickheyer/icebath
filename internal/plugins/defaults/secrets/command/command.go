package command

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/command/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/command/secrets"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/command/security"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	secrets.Register(registries.Secrets)
	security.Register(registries.Security)
}
