package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
)

// Settings of what the app does as a person quits it: whether it says what the sessions written to did and how to come back to them, and
// what work it leaves running; and whether the next start opens the windows it had again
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
		About:  "What the app keeps and says as you quit",
		Order:  85,
		Into:   config.GeneralKey,
		Settings: []config.Setting{
			{Key: Summary, Title: "Summary on quit", About: "Say what each session you wrote to did, and how to come back to it, once you quit.",
				Help: "It stays in your terminal below the app, with the work still running that you leave behind.", Default: true},
			{Key: Reopen, Title: "Reopen windows", About: "Open the windows of the last run as they were, each chat on the session it showed.",
				Help: "They are kept as you quit, for the profile the app works on then. Off opens a new chat, or the newest session where " +
					"Open the newest session says so.",
				Default: true, Apply: config.Restart},
		},
	}}
}
