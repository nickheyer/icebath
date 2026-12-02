package command

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/command/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/command/secrets"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/command/security"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	secrets.Register(registries.Secrets)
	security.Register(registries.Security)
}
