package setup

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/setup"
	"github.com/lotekrelay/icebath/v2/pkg/firstrun"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type steps struct {
	gateway *gateway.Gateway
}

// Register registers the first-run setup step for chat apps.
func Register(host *setup.Setup, gw *gateway.Gateway) {
	host.Register(steps{gateway: gw})
}

func (s steps) Steps(*config.Config) []setup.Step {
	return []setup.Step{{Step: firstrun.Step{ID: "chat-apps", Title: "Chat apps", Order: 80, Slash: "/chatapps",
		About: "Chat apps where users can message the agent (e.g., Telegram, Slack, Discord), configured with bot tokens and access rules."},
		Look: s.look}}
}

// look reports configured chat apps and enabled apps missing credentials (skipping default-enabled unconfigured apps).
func (s steps) look(_ context.Context, cfg *config.Config, _ setup.Caller) firstrun.Found {
	var set, half []string
	for _, platform := range s.gateway.Platforms(cfg) {
		switch {
		case gateway.Wanted(cfg, platform):
			set = append(set, platform.Title)
		case gateway.Chosen(cfg, platform):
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
