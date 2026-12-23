package shellhooks

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/migrate"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/security"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/slash"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/status"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	shell := hooks.Register(registries.Hooks, registries.Packages.Host(), registries.Terminal.Host())
	shell.Hears(registries.Gateway)
	// A person opening a session is asked through its approval prompts to approve the hooks and hook folders waiting for approval.
	shell.Asking(registries.Approvals.Host())
	registerProfile(registries.Profile, registries.Config, shell)
	verbs := server.Register(registries.Server, registries.Config, shell, registries.Hooks.Host(), registries.Tools)
	slash.Register(registries.Slash, verbs)
	doctor.Register(registries.Doctor, shell)
	security.Register(registries.Security, shell)
	status.Register(registries.Status, shell)
	migrate.Register(registries.Migrate, shell)
	registerBackup(registries.Backup)
}
