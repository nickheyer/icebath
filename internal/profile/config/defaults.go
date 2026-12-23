package config

import "github.com/lotekrelay/icebath/v2/internal/config"

func Register(cfg *config.Config, profiles func() []config.Option) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Global: true,
		Title:  "Profiles",
		About:  "Separate sets of settings, providers and sessions",
		Group:  config.GroupApp,
		Order:  30,
		Settings: []config.Setting{
			{Key: Start, Title: "Start profile", About: "Profile the server starts on and calls use by default.", Default: "default",
				Options: profiles,
				Custom:  true,
				Domain: &config.Domain{
					Domain:  "profiles",
					Service: "icebath.profile.v1.ProfileService",
					RPCs:    []string{"List", "Show", "SetOpening"},
					Label:   "Profiles",
				}},
			{Key: Isolated, Title: "Isolated server", About: "A server started on a named profile lists only that profile.", Default: false,
				Help: "Clients see only that profile, though they can still open others by name. Separate accounts keep profiles apart."},
		},
	}})
}
