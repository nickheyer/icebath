package computeruse

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/cua"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/drivers"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/gateway"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/security"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/slash"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/tools"
)

func Register(registries *plugins.Registries) {
	driver := cua.New(registries.Terminal.Host(), registries.Packages.Host(), registries.Desktop.Host())
	catalog := drivers.Register(registries.Extensions, driver)
	config.Register(registries.Config, catalog.Options)
	packages.Register(registries.Packages, driver.Settle)
	tools.Register(registries.Tools, registries.Sessions, driver, catalog, registries.Approvals.Host())
	verbs := server.NewVerbs(driver, catalog)
	server.Register(registries.Server, registries.Config, verbs)
	doctor.Register(registries.Doctor, driver, catalog)
	security.Register(registries.Security)
	gateway.Register(registries.Gateway)
	slash.Register(registries.Slash, verbs)
	registerUninstall(registries.Uninstall, registries.Packages.Host())
}
