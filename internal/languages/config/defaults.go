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
				Help: "Automatic speaks the language of this computer, or the one a chat app says the person uses. Words of your own go in " +
					"the locales folder of the profile.",
				Default: "", Zero: "Automatic", Env: []string{UseVariable}, NamesOf: languages, Picks: PickLanguage, Slash: "language"},
			{Key: Agent, Title: "Tell the agent", About: "Ask the agent to write to you in your language as well.", Default: true},
			{Key: Folder, Title: "Catalog folder", About: "A folder of catalogs read in place of the ones icebath carries.",
				Help:    "For translators: a folder holding a folder of YAML files for each language, as icebath carries them.",
				Default: "", Zero: "The bundled ones", Env: []string{FolderVariable}, Advanced: true,
				Path: &config.Path{Kind: config.PathFolder}},
		},
	}})
}
