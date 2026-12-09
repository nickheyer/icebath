package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
)

// Quit settings for what the app does when the user quits: whether it prints a summary for each session that got a user message,
// with the way to resume it and the work that stays running, and whether the next start reopens the windows that were open
const (
	Quit    = Key + ".quit"
	Summary = Quit + ".summary"
	Reopen  = Quit + ".reopen"
)

// Section of quitting the app, folded into General
func quit() config.Sections {
	return config.Sections{{
		Key:    Quit,
		Parent: Key,
		Title:  "Quitting",
		About:  "Exit behavior and window restoration",
		Order:  85,
		Into:   config.GeneralKey,
		Settings: []config.Setting{
			{Key: Summary, Title: "Exit summary", About: "Show session summaries and resume instructions when you quit.",
				Help: "Printed in the terminal, including any work left running.", Default: true},
			{Key: Reopen, Title: "Reopen windows", About: "Restore windows and their sessions at startup.",
				Help:    "Disable to open a new session, or the latest session when Resume latest is enabled.",
				Default: true, Apply: config.Restart},
		},
	}}
}
