package app

import (
	"cmp"
	"os"
	"path/filepath"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// File storing the last detected light/dark background per terminal program for initial-frame theme selection.
const backgroundsFile = "terminal-backgrounds.json"

// terminalName returns the terminal identifier from TERM_PROGRAM, TERM, or "terminal".
func terminalName() string {
	return cmp.Or(os.Getenv("TERM_PROGRAM"), os.Getenv("TERM"), "terminal")
}

// backgroundsPath returns the path to the terminal backgrounds file.
func (a *App) backgroundsPath() string {
	return filepath.Join(a.config.Dir(), backgroundsFile)
}

// background returns the previously saved background (tui.LookLight or tui.LookDark) for the current terminal, or empty if unknown.
func (a *App) background() string {
	kept, _ := fsx.ReadJSON[map[string]string](a.backgroundsPath())
	switch said := kept[terminalName()]; said {
	case tui.LookLight, tui.LookDark:
		return said
	}
	return ""
}

// rememberBackground persists the detected terminal background under a file lock.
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
		log.Debug().Err(err).Msg("Failed to save terminal background color")
	}
}
