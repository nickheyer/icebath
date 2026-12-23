package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: terminalconfig.Key,
		Title:  "This computer",
		About:  "Run commands on this computer",
		Order:  10,
		Settings: []config.Setting{
			{Key: Persistent, Title: "Persist variables", About: "Preserve exported environment variables between commands.",
				Help: "Disable to start each command with a fresh environment.", Default: true, Env: []string{"TERMINAL_LOCAL_PERSISTENT"}},
			{Key: SourceBashrc, Title: "Dotfiles", About: "Load your usual shell startup files before commands run.",
				Help: "Ignored when Startup files are set.", Default: true},
			{Key: InitFiles, Title: "Startup files", About: "Custom shell startup files to load instead of your usual files.", Default: []string{},
				Empty: true, Entry: &config.Entry{Noun: "file"}, Path: &config.Path{Kind: config.PathFile, Exists: true}, Split: config.SplitLines},
		},
	}})
}
