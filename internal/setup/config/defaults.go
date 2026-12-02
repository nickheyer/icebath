package config

import "github.com/nickheyer/icebath/v2/internal/config"

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "First run",
		About: "What icebath asks the first time it opens",
		Into:  config.GeneralKey,
		Order: 5,
		Settings: []config.Setting{
			{Key: Open, Title: "Open by itself", About: "Open the steps of setting icebath up as it starts while something it needs is missing.",
				Help: "Off opens them only when you type /setup. A first run you finished never opens by itself again.", Default: true,
				Slash: "setup"},
			{Key: ProfileOffer, Title: "Learn about you", About: "Whether the agent offers to learn about you at your very first message.",
				Help: "The agent asks before it looks anything up, and you can say no or do it later.", Default: ProfileAsk,
				Options: config.Options(
					config.Option{Value: ProfileAsk, Title: "Ask", About: "The agent offers once, after it says hello"},
					config.Option{Value: ProfileOff, Title: "Off", About: "The agent says hello and points at /help"},
				)},
			{Key: Seen, Title: "Tips told", About: "Tips of the first days already told, so none is told twice.", Default: []string{},
				Internal: true},
		},
	}})
}
