package config

import "github.com/lotekrelay/icebath/v2/internal/config"

// Register adds the first-run settings to cfg.
func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "First run",
		About: "First-run setup",
		Into:  config.GeneralKey,
		Order: 5,
		Settings: []config.Setting{
			{Key: ProfileOffer, Title: "Personalization", About: "Offer personalization after your first message.",
				Help: "The agent asks before looking anything up. You can decline or return later.", Default: ProfileAsk,
				Options: config.Options(
					config.Option{Value: ProfileAsk, Title: "Ask", About: "Offer once after the initial greeting"},
					config.Option{Value: ProfileOff, Title: "Off", About: "Greet and show /help without offering personalization"},
				)},
			{Key: Seen, Title: "Offers made", About: "One-time offers the agent already made, so each is made once.", Default: []string{},
				Internal: true},
		},
	}})
}
