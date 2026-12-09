package verify

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/tools"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	// The session stores and the runner tell a chat app's sessions apart. A notice about a ledger file that was moved away reaches the user
	// in the place where their notices arrive
	ledger := tools.Register(registries.Tools, registries.Terminal.Host(), registries.Sessions, registries.Runner)
	server.Register(registries.Server, registries.Config, ledger, registries.Terminal.Host(), registries.Sessions)
	cli.Register(registries.CLI)
	registerBackup(registries.Backup)
	registerStatus(registries.Status)
}
