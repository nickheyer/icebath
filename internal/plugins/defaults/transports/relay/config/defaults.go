package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Relay",
		About: "Your providers served to programs of yours that hold a key",
		Group: config.GroupModels,
		Order: 80,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Take requests", About: "Let programs of yours reach your providers through icebath.", Default: false,
				Help: "Each program needs a key made on the page of the relay. Your providers' terms decide whether their subscriptions may serve " +
					"other programs."},
			{Key: Providers, Title: "Providers offered", About: "The providers programs may reach through the relay.", Default: []string{},
				Zero: "Every provider", Picks: providerconfig.PickProvider, Entry: &config.Entry{Noun: "provider"}},
			{Key: Address, Title: "Address", About: "The address and port of this computer the relay takes requests at.",
				Help: "Such as 127.0.0.1:8645. Only this computer reaches an address that starts with 127.", Default: DefaultAddress,
				Apply: config.Restart, Advanced: true},
			{Key: Remote, Title: "Other computers", About: "Let the relay take an address other computers reach.", Default: false,
				Help:  "Every request still needs a key, sent in the clear without TLS. Turn it on only on a network you trust.",
				Apply: config.Restart, Advanced: true},
		},
	}})
}
