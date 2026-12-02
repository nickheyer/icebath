package verify

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/tools"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	// The session stores and the runner tell a chat app's sessions apart, and the person hears of a ledger file set aside where their
	// notices reach them
	ledger := tools.Register(registries.Tools, registries.Terminal.Host(), registries.Sessions, registries.Runner)
	server.Register(registries.Server, registries.Config, ledger, registries.Terminal.Host(), registries.Sessions)
	app.Register(registries.App, registries.Views)
	cli.Register(registries.CLI)
	backup.Register(registries.Backup)
	status.Register(registries.Status)
}
