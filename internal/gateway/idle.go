package gateway

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// Calls each for every chat app of the profile of the settings that has what it needs to connect while the profile has it turned off, with
// what a user calls the app. An app that needs no settings to connect is never one of them
func (g *Gateway) Idle(cfg *config.Config, each func(title string)) {
	for _, platform := range g.Platforms(cfg) {
		if !cfg.GetBool(gatewayconfig.Enabled(platform.Name)) && platform.Ready != nil && platform.Ready(cfg) {
			each(platform.Title)
		}
	}
}
