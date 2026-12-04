package app

import (
	"cmp"
	"os"
	"path/filepath"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// File in the settings folder of the light or dark of the background each terminal program had when last told, by the name the terminal
// gives itself, which the first frame of the next run in it is drawn for until it answers
const backgroundsFile = "terminal-backgrounds.json"

// Name of the terminal program the app runs in, as the file keeps it: what TERM_PROGRAM says, otherwise TERM
func terminalName() string {
	return cmp.Or(os.Getenv("TERM_PROGRAM"), os.Getenv("TERM"), "terminal")
}

// The file of the backgrounds of the terminals
func (a *App) backgroundsPath() string {
	return filepath.Join(a.config.Dir(), backgroundsFile)
}

// What this terminal's background was the run before, tui.LookLight, tui.LookDark or empty
func (a *App) background() string {
	kept, _ := fsx.ReadJSON[map[string]string](a.backgroundsPath())
	switch said := kept[terminalName()]; said {
	case tui.LookLight, tui.LookDark:
		return said
	}
	return ""
}

// Keeps what this terminal's background is for the next run in it, under the lock of the file so no other terminal's is lost
func (a *App) rememberBackground(dark bool) {
	said := tui.LookLight
	if dark {
		said = tui.LookDark
	}
	err := fsx.UpdateJSON(a.backgroundsPath(), 0o600, func(kept *map[string]string) error {
		if *kept == nil {
			*kept = map[string]string{}
		}
		(*kept)[terminalName()] = said
		return nil
	})
	if err != nil {
		log.Debug().Err(err).Msg("The terminal background color was not saved for the next start")
	}
}
