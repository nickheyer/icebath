package config

import "github.com/nickheyer/icebath/v2/internal/config"

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Peers",
		About: "Other icebaths this profile reaches over the network",
		Group: config.GroupApp,
		Order: 42,
		Settings: []config.Setting{
			{Key: List, Title: "Known icebaths", About: "The icebaths this profile talks to and seats in rooms, each by a name you give it.",
				Help: "Each by the address of its server and the profile there. The key that profile takes is kept in the .env of this " +
					"profile, as " + KeyPrefix + "<NAME>_KEY with the name in capitals.",
				Default: map[string]any{}, Zero: "None", Entry: &config.Entry{Noun: "peer", Fields: []config.Setting{
					{Key: URL, Title: "Address", About: "The address of the server of that icebath, such as http://spark.lan:7433.", Default: "",
						Need: true, Starts: []string{"https://", "http://"}},
					{Key: Profile, Title: "Profile there", About: "The profile of that icebath this peer stands for.",
						Help: "With none, the profile the server of that icebath runs on.", Default: "", Zero: "The server's own"},
					{Key: Note, Title: "Note", About: "What this peer is, in your words.", Default: ""},
				}}},
		},
	}})
}
