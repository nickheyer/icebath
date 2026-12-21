package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
)

// Quit settings for exit summaries and session restoration.
const (
	Quit    = Key + ".quit"
	Summary = Quit + ".summary"
	Reopen  = Quit + ".reopen"
)

// quit returns the Quitting section folded into General.
func quit() config.Sections {
	return config.Sections{{
		Key:     Quit,
		Parent:  Key,
		Title:   "Quitting",
		About:   "Exit summary and session restoration",
		Order:   85,
		Into:    config.GeneralKey,
		Clients: []string{config.ClientTUI},
		Settings: []config.Setting{
			{Key: Summary, Title: "Exit summary", About: "Show session summaries and resume instructions when you quit.",
				Help: "Printed in the terminal, including any work left running.", Default: true},
			{Key: Reopen, Title: "Reopen sessions", About: "Restore open sessions and layout at startup.",
				Help:    "Disable to open a new session, or the latest session when Resume latest is enabled.",
				Default: true, Apply: config.Restart},
		},
	}}
}
