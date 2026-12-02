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

// Which chat apps of the profile are set up to connect, and those turned on that still lack what they connect with
func (s steps) look(_ context.Context, cfg *config.Config) firstrun.Found {
	var set, half []string
	for _, platform := range s.gateway.Platforms(cfg) {
		on := cfg.GetBool(gatewayconfig.Enabled(platform.Name))
		ready := platform.Ready == nil || platform.Ready(cfg)
		switch {
		case on && ready:
			set = append(set, platform.Title)
		case on:
			half = append(half, platform.Title)
		}
	}
	switch {
	case len(half) == 1:
		return firstrun.Found{Lacks: true, Done: len(set) > 0, Offers: half,
			Said: strs.Capital(half[0]) + " is turned on but lacks what it connects with."}
	case len(half) > 1:
		return firstrun.Found{Lacks: true, Done: len(set) > 0, Offers: half,
			Said: strs.Capital(strs.And(half)) + " are turned on but lack what they connect with."}
	case len(set) == 1:
		return firstrun.Found{Done: true, Said: strs.Capital(set[0]) + " is set up."}
	case len(set) > 1:
		return firstrun.Found{Done: true, Said: strs.Capital(strs.And(set)) + " are set up."}
	}
	return firstrun.Found{Said: "No chat app is set up. The agent answers in this app alone."}
}
