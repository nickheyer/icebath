package app

import (
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// File in icebath's own folder of the windows the app had on each profile as it was last quit, by the name of the profile, which the next
// start on that profile opens again while Reopen windows says so; this computer's alone, as backgroundsFile is
const windowsFile = "windows.json"

// The file of the windows, empty where icebath has no folder
func windowsPath() string {
	root, _, err := profile.Home()
	if err != nil {
		return ""
	}
	return filepath.Join(root, windowsFile)
}

// The windows of every profile as the file keeps them, none for a file that is not there or does not read
func readWindows(path string) map[string]wm.Layout {
	kept := map[string]wm.Layout{}
	if data, err := os.ReadFile(path); err == nil {
		json.Unmarshal(data, &kept)
	}
	return kept
}

// Profile the windows are kept under: the one the window works on, else this process's
func (a *App) windowsProfile() string {
	return cmp.Or(a.window.Profile(), a.config.Profile())
}

// The windows the app had on its profile as it was last quit, nil for none
func (a *App) windows() *wm.Layout {
	path := windowsPath()
	if path == "" {
		return nil
	}
	kept, ok := readWindows(path)[a.windowsProfile()]
	if !ok {
		return nil
	}
	return &kept
}

// Keeps the windows the app has as it quits for the next start on the profile it works on then, the other profiles' left as they are;
// a file that can't be written is said in the log
func (a *App) keepWindows(layout wm.Layout) {
	path := windowsPath()
	if path == "" {
		return
	}
	kept := readWindows(path)
	kept[a.windowsProfile()] = layout
	data, err := json.Marshal(kept)
	if err == nil {
		err = fsx.Write(path, data, 0o600)
	}
	if err != nil {
		log.Warn().Err(err).Msg("The windows of the app were not kept for the next start")
	}
}
