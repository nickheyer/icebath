package config

import "github.com/nickheyer/icebath/v2/internal/config"

// Registers the settings of the languages, the language a profile speaks named among those it has
func Register(cfg *config.Config, languages func(values *config.Config) []config.Option) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Language",
		About: "Interface language",
		Into:  config.GeneralKey,
		Order: 5,
		Settings: []config.Setting{
			{Key: Use, Title: "Language", About: "Language for screens, messages and replies.",
				Help: "Empty uses this computer's language, or the language a chat app reports for its user. Put your own catalogs in " +
					"the profile's locales folder.",
				Default: "", Empty: true, Env: []string{UseVariable}, NamesOf: languages, Picks: PickLanguage, Slash: "language"},
			{Key: Agent, Title: "Tell the agent", About: "Ask the agent to write to you in your language as well.", Default: true},
			{Key: Folder, Title: "Catalog folder", About: "Translation catalogs in this folder override the bundled translations.",
				Help:    "Use one subfolder per language containing YAML catalogs.",
				Default: "", Empty: true, Env: []string{FolderVariable}, Advanced: true,
				Path: &config.Path{Kind: config.PathFolder}},
		},
	}})
}
