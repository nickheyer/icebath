package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: terminalconfig.Key,
		Title:  "This computer",
		About:  "Commands that run right on this computer",
		Order:  10,
		Settings: []config.Setting{
			{Key: Persistent, Title: "Exports", About: "Keep the variables that a command exports for the commands after it.",
				Help: "When off, each command starts fresh.", Default: true, Env: []string{"TERMINAL_LOCAL_PERSISTENT"}},
			{Key: SourceBashrc, Title: "Dotfiles", About: "Load your usual shell startup files before commands run.",
				Help: "Has no effect while Startup holds any file.", Default: true},
			{Key: InitFiles, Title: "Startup", About: "Files loaded before commands run, in place of your usual ones.", Default: []string{},
				Empty: true, Entry: &config.Entry{Noun: "file"}, Path: &config.Path{Kind: config.PathFile, Exists: true}, Split: config.SplitLines},
		},
	}})
}
