package bitwarden

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/packages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/secrets"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/vault"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	packages.Register(registries.Packages)
	store := secrets.Register(registries.Secrets, registries.Packages)
	vault.Register(registries.Vault)
	slash.Register(registries.Slash, server.Register(registries.Server, registries.Config, store))
	registerSecurity(registries.Security, store)
	registerBackup(registries.Backup)
}
