// Package browser registers the Chromium package, the browser tools (browser_exec, browser_cdp, browser_dialog, browser_vault),
// BrowserService and /browser.
package browser

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/browser/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/browser/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/browser/packages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/browser/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/browser/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/browser/tools"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	packages.Register(registries.Packages)
	b := tools.Register(registries.Tools, registries.Sessions, registries.Profile, registries.Config, registries.Browser.Host(),
		registries.Desktop.Host(), registries.Terminal.Host(), registries.Vault.Host(), registries.Packages.Host())
	b.WithApprovals(registries.Approvals.Host())
	registries.Browser.Register(b.Launcher())
	registries.Vault.Register(b.Logins())
	verbs := server.Register(registries.Server, registries.Config, b, registries.Browser.Host(), registries.Windows)
	slash.Register(registries.Slash, verbs)
	doctor.Register(registries.Doctor, b, registries.Browser.Host(), registries.Packages.Host())
	registerUninstall(registries.Uninstall, b)
	registerBackup(registries.Backup)
	registerStatus(registries.Status)
}
