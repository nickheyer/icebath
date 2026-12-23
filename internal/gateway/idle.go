package gateway

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// Idle invokes each with the title of every disabled platform in cfg that already has valid setup.
func (g *Gateway) Idle(cfg *config.Config, each func(title string)) {
	for _, platform := range g.Platforms(cfg) {
		if !cfg.GetBool(gatewayconfig.Enabled(platform.Name)) && platform.Ready != nil && platform.Ready(cfg) {
			each(platform.Title)
		}
	}
}
