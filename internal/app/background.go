package app

import (
	"cmp"
	"os"
	"path/filepath"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// backgroundsFile is the file in the settings folder that records, for each terminal program by the name it reports, whether its
// background was light or dark at the last report. The next run in that terminal draws its first frames for that background until the
// terminal answers
const backgroundsFile = "terminal-backgrounds.json"

// terminalName returns the name that the backgrounds file uses for the terminal program running the app: TERM_PROGRAM, otherwise TERM,
// otherwise terminal
func terminalName() string {
	return cmp.Or(os.Getenv("TERM_PROGRAM"), os.Getenv("TERM"), "terminal")
}

// backgroundsPath returns the path to the terminal backgrounds file
func (a *App) backgroundsPath() string {
	return filepath.Join(a.config.Dir(), backgroundsFile)
}

// background returns the background that this terminal had in the previous run: tui.LookLight, tui.LookDark, or an empty string when the
// file has no light or dark entry for the terminal
func (a *App) background() string {
	kept, _ := fsx.ReadJSON[map[string]string](a.backgroundsPath())
	switch said := kept[terminalName()]; said {
	case tui.LookLight, tui.LookDark:
		return said
	}
	return ""
}

// rememberBackground saves this terminal background for the next run in the terminal. It updates the file under its lock, so an entry that
// another terminal writes at the same time is not lost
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
