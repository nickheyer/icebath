package browser

import "github.com/nickheyer/icebath/v2/internal/browser"

func Register(host *browser.Browser) *browser.Registry {
	registry := new(browser.Registry)
	host.Register(registry)
	return registry
}
