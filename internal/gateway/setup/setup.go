package setup

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/setup"
	"github.com/nickheyer/icebath/v2/pkg/firstrun"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type steps struct {
	gateway *gateway.Gateway
}

// Registers the setup step for the chat apps people use to write to the agent, for example Telegram and Slack
func Register(host *setup.Setup, gw *gateway.Gateway) {
	host.Register(steps{gateway: gw})
}

func (s steps) Steps(*config.Config) []setup.Step {
	return []setup.Step{{Step: firstrun.Step{ID: "chat-apps", Title: "Chat apps", Order: 80, Slash: "/chatapps",
		About: "Chat apps you and others write to the agent on, such as Telegram, Slack or Discord, each with its bot's token and who " +
			"may write."}, Look: s.look}}
}

// Chat apps in the profile that are set up to connect, and the apps the user turned on that still lack credentials. An app that is only
// on by default and lacks credentials is in neither list
func (s steps) look(_ context.Context, cfg *config.Config) firstrun.Found {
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
