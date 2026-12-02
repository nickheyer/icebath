package app

import (
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// File in icebath's own folder of the light or dark of the background each terminal program had when last told, by the name the
// terminal gives itself, which the first frame of the next run in it is worn for until it answers
const backgroundsFile = "terminal-backgrounds.json"

// Name of the terminal program the window runs in, as the file keeps it: what TERM_PROGRAM says, else TERM
func terminalName() string {
	return cmp.Or(os.Getenv("TERM_PROGRAM"), os.Getenv("TERM"), "terminal")
}

// The file of the backgrounds of the terminals, empty where icebath has no folder
func backgroundsPath() string {
	root, _, err := profile.Home()
	if err != nil {
		return ""
	}
	return filepath.Join(root, backgroundsFile)
}

// The backgrounds of the terminals as the file keeps them, none for a file that is not there or does not read
func readBackgrounds(path string) map[string]string {
	kept := map[string]string{}
	if data, err := os.ReadFile(path); err == nil {
		json.Unmarshal(data, &kept)
	}
	return kept
}

// What this terminal's background was the run before, tui.LookLight, tui.LookDark or empty
func (a *App) background() string {
	path := backgroundsPath()
	if path == "" {
		return ""
	}
	a.backgrounds.Lock()
	defer a.backgrounds.Unlock()
	switch said := readBackgrounds(path)[terminalName()]; said {
	case tui.LookLight, tui.LookDark:
		return said
	}
	return ""
}

// Keeps what this terminal's background is for the next run in it, the file written only when that changed
func (a *App) rememberBackground(dark bool) {
	path := backgroundsPath()
	if path == "" {
		return
	}
	a.backgrounds.Lock()
	defer a.backgrounds.Unlock()
	kept := readBackgrounds(path)
	said := tui.LookLight
	if dark {
		said = tui.LookDark
	}
	if kept[terminalName()] == said {
		return
	}
	kept[terminalName()] = said
	if data, err := json.Marshal(kept); err == nil {
		fsx.Write(path, data, 0o600)
	}
}
