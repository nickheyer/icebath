// The browser tools as a plugin: Chromium declared to the package host, browser_exec, browser_cdp, browser_dialog and browser_vault, /browser
// and `icebath browser`
package browser

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/browser/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/browser/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/browser/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/browser/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/browser/packages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/browser/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/browser/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/browser/tools"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/browser/uninstall"
)

func Register(registries *plugins.Registries) {
	packages.Register(registries.Packages)
	b := tools.Register(registries.Tools, registries.Sessions, registries.Profile, registries.Config, registries.Browser.Host(),
		registries.Desktop.Host(), registries.Terminal.Host(), registries.Vault.Host(), registries.Packages.Host())
	registries.Browser.Register(b.Launcher())
	server.Register(registries.Server, registries.Config, b, registries.Browser.Host())
	doctor.Register(registries.Doctor, b, registries.Browser.Host(), registries.Packages.Host())
	app.Register(registries.App, registries.Views)
	cli.Register(registries.CLI, tools.Browsers())
	uninstall.Register(registries.Uninstall, b)
	backup.Register(registries.Backup)
	status.Register(registries.Status)
}
