package onepassword

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/onepassword/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/onepassword/secrets"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/onepassword/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/onepassword/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/onepassword/terminal"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/onepassword/vault"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	store := secrets.Register(registries.Secrets)
	vault.Register(registries.Vault)
	terminal.Register(registries.Terminal)
	slash.Register(registries.Slash, server.Register(registries.Server, registries.Config, store))
	registerSecurity(registries.Security)
	registerBackup(registries.Backup)
}
