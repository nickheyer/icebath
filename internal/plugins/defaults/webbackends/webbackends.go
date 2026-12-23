package webbackends

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/brave"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/ddgs"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/exa"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/firecrawl"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/keenable"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/openainative"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/parallel"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/perplexity"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/searxng"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/tavily"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/xai"
)

// Register registers web search backends in priority order, which also governs free-plan rotation.
func Register(registries *plugins.Registries) {
	tavily.Register(registries)
	perplexity.Register(registries)
	exa.Register(registries)
	parallel.Register(registries)
	keenable.Register(registries)
	firecrawl.Register(registries)
	searxng.Register(registries)
	brave.Register(registries)
	ddgs.Register(registries)
	xai.Register(registries)
	openainative.Register(registries)
}
