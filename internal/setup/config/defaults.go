package config

import "github.com/nickheyer/icebath/v2/internal/config"

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "First run",
		About: "First-run setup",
		Into:  config.GeneralKey,
		Order: 5,
		Settings: []config.Setting{
			{Key: Open, Title: "Automatic setup", About: "Open setup at startup when required settings are missing.",
				Help: "When disabled, open setup with /setup. Completed setup never reopens automatically.", Default: true,
				Slash: "setup"},
			{Key: ProfileOffer, Title: "Personalization", About: "Offer personalization after your first message.",
				Help: "The agent asks before looking anything up. You can decline or return later.", Default: ProfileAsk,
				Options: config.Options(
					config.Option{Value: ProfileAsk, Title: "Ask", About: "Offer once after the initial greeting"},
					config.Option{Value: ProfileOff, Title: "Off", About: "Greet and show /help without offering personalization"},
				)},
			{Key: Seen, Title: "Shown tips", About: "Previously shown tips, so each appears only once.", Default: []string{},
				Internal: true},
		},
	}})
}
