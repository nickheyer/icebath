package config

import "github.com/nickheyer/icebath/v2/internal/config"

// Registers the settings of the languages, the language a profile speaks named among those it has
func Register(cfg *config.Config, languages func(values *config.Config) []config.Option) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Language",
		About: "The language icebath speaks to you in",
		Into:  config.GeneralKey,
		Order: 5,
		Settings: []config.Setting{
			{Key: Use, Title: "Language", About: "The language of every screen, message and answer of icebath.",
				Help: "Empty uses this computer's language, or the language a chat app reports for its user. Put your own catalogs in " +
					"the profile's locales folder.",
				Default: "", Empty: true, Env: []string{UseVariable}, NamesOf: languages, Picks: PickLanguage, Slash: "language"},
			{Key: Agent, Title: "Tell the agent", About: "Ask the agent to write to you in your language as well.", Default: true},
			{Key: Folder, Title: "Catalog folder", About: "A folder of catalogs read in place of the ones icebath carries.",
				Help:    "For translators: a folder holding a folder of YAML files for each language, as icebath carries them.",
				Default: "", Empty: true, Env: []string{FolderVariable}, Advanced: true,
				Path: &config.Path{Kind: config.PathFolder}},
		},
	}})
}
