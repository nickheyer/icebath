package config

import "github.com/nickheyer/icebath/v2/internal/config"

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Peers",
		About: "Connect to other icebath instances",
		Group: config.GroupApp,
		Order: 42,
		Settings: []config.Setting{
			{Key: List, Title: "Connections", About: "Named connections to remote profiles for conversations and rooms.",
				Help:    "Set the server URL and remote profile. Store its API key in this profile's .env as " + KeyPrefix + "<NAME>_KEY, with the connection name in uppercase.",
				Default: map[string]any{}, Empty: true, Entry: &config.Entry{Noun: "peer", Fields: []config.Setting{
					{Key: URL, Title: "Address", About: "Remote icebath server URL.", Default: "",
						Need: true, Starts: []string{"https://", "http://"}},
					{Key: Profile, Title: "Remote profile", About: "Profile to connect to on the remote server.",
						Help: "Leave empty to use the remote server's default profile.", Default: "", Empty: true},
					{Key: Note, Title: "Note", About: "Optional description of this connection.", Default: ""},
				}}},
		},
	}})
}
