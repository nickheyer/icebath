package setup

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/setup"
	"github.com/nickheyer/icebath/v2/pkg/firstrun"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type steps struct {
	gateway *gateway.Gateway
}

// Registers the step of the chat apps people write to the agent on, such as Telegram and Slack
func Register(host *setup.Setup, gw *gateway.Gateway) {
	host.Register(steps{gateway: gw})
}

func (s steps) Steps(*config.Config) []setup.Step {
	return []setup.Step{{Step: firstrun.Step{ID: "chat-apps", Title: "Chat apps", Order: 80, Slash: "/chatapps",
		About: "Chat apps you and others write to the agent on, such as Telegram, Slack or Discord, each with its bot's token and who " +
			"may write."}, Look: s.look}}
}

// Which chat apps of the profile are set up to connect, and those explicitly enabled that still lack credentials.
func (s steps) look(_ context.Context, cfg *config.Config) firstrun.Found {
	var set, half []string
	for _, platform := range s.gateway.Platforms(cfg) {
		on := cfg.GetBool(gatewayconfig.Enabled(platform.Name))
		ready := platform.Ready == nil || platform.Ready(cfg)
		switch {
		case on && ready:
			set = append(set, platform.Title)
		case on && cfg.Configured(gatewayconfig.Enabled(platform.Name)):
			half = append(half, platform.Title)
		}
	}
	switch {
	case len(half) == 1:
		return firstrun.Found{Lacks: true, Done: len(set) > 0, Offers: set,
			Said: strs.Capital(half[0]) + " is enabled but missing credentials."}
	case len(half) > 1:
		return firstrun.Found{Lacks: true, Done: len(set) > 0, Offers: set,
			Said: strs.Capital(strs.And(half)) + " are enabled but missing credentials."}
	case len(set) == 1:
		return firstrun.Found{Done: true, Offers: set, Said: strs.Capital(set[0]) + " is configured."}
	case len(set) > 1:
		return firstrun.Found{Done: true, Offers: set, Said: strs.Capital(strs.And(set)) + " are configured."}
	}
	return firstrun.Found{Said: "No chat apps configured yet."}
}
