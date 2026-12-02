package computeruse

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/cua"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/packages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/programs"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/tools"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/uninstall"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	driver := cua.New(registries.Terminal.Host(), registries.Packages.Host(), registries.Desktop.Host())
	packages.Register(registries.Packages, driver.Settle)
	tools.Register(registries.Tools, registries.Sessions, driver, registries.Approvals.Host())
	server.Register(registries.Server, registries.Config, driver)
	doctor.Register(registries.Doctor, driver)
	security.Register(registries.Security)
	app.Register(registries.App, registries.Views)
	programs.Register(registries.Programs)
	cli.Register(registries.CLI)
	uninstall.Register(registries.Uninstall, registries.Packages.Host())
}
