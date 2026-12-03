package views

import toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"

// The registry plugins register their views on is the host's own, so a window that reads the views of the plugins reads with them what is
// registered on the host apart from any plugin, such as what extensions show around the windows
func Register(host *toolsapp.Views) *toolsapp.Registry {
	return &host.Registry
}
