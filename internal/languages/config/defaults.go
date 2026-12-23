package config

import "github.com/lotekrelay/icebath/v2/internal/config"

// Register adds language settings and available language options to cfg.
func Register(cfg *config.Config, languages func(values *config.Config) []config.Option) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Language",
		About: "Language of messages and replies",
		Into:  config.GeneralKey,
		Order: 5,
		Settings: []config.Setting{
			{Key: Use, Title: "Language", About: "Language for messages, replies and the text clients show.",
				Help: "Uses the system language or the chat app's user language when blank. Put custom catalogs in " +
					"the profile's locales folder.",
				Default: "", Empty: true, Env: []string{UseVariable}, NamesOf: languages, Picks: PickLanguage, Slash: "language"},
			{Key: Agent, Title: "Tell the agent", About: "Ask the agent to reply in your language.", Default: true},
			{Key: Folder, Title: "Catalog folder", About: "Translation catalogs in this folder override the bundled translations.",
				Help:    "Use one subfolder per language containing YAML catalogs.",
				Default: "", Empty: true, Env: []string{FolderVariable}, Advanced: true,
				Path: &config.Path{Kind: config.PathFolder}},
		},
	}})
}
