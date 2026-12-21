package computeruse

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/cua"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/drivers"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/gateway"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/packages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/tools"
)

func Register(registries *plugins.Registries) {
	driver := cua.New(registries.Terminal.Host(), registries.Packages.Host(), registries.Desktop.Host())
	catalog := drivers.Register(registries.Extensions, driver)
	config.Register(registries.Config, catalog.Options)
	packages.Register(registries.Packages, driver.Settle)
	tools.Register(registries.Tools, registries.Sessions, driver, catalog, registries.Approvals.Host())
	server.Register(registries.Server, registries.Config, driver, catalog)
	doctor.Register(registries.Doctor, driver, catalog)
	security.Register(registries.Security)
	gateway.Register(registries.Gateway)
	slash.Register(registries.Slash, driver, catalog)
	cli.Register(registries.CLI)
	registerUninstall(registries.Uninstall, registries.Packages.Host())
}
