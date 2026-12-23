package browsers

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/browsers/browserbase"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/browsers/browseruse"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/firecrawl"
)

// Register registers the cloud browser providers in auto-detection priority order.
func Register(registries *plugins.Registries) {
	browseruse.Register(registries)
	browserbase.Register(registries)
	firecrawl.RegisterBrowser(registries)
}
