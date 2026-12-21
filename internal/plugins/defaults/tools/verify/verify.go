package verify

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/tools"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	// Pass session stores and runner to distinguish chat app sessions and surface ledger migration notices.
	ledger := tools.Register(registries.Tools, registries.Terminal.Host(), registries.Sessions, registries.Runner)
	server.Register(registries.Server, registries.Config, registries.Tools, registries.Approvals.Host(), ledger, registries.Terminal.Host(),
		registries.Sessions)
	cli.Register(registries.CLI)
	registerBackup(registries.Backup)
	registerStatus(registries.Status)
	slash.Register(registries.Slash, report{})
}
