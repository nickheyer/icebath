package app

import (
	"path/filepath"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/state"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// File in the settings folder with the window layout of each start profile, reopened while Reopen windows is on
const layoutsFile = "layouts.json"

// Path of the layouts file
func (a *App) layoutsPath() string {
	return filepath.Join(a.config.Dir(), layoutsFile)
}

// Key of this terminal's layout: the profile it started on, prefixed with the server address when it started on another computer's
// server. It stays the same when the terminal connects to another server
func (a *App) layoutKey() string {
	if a.started == "" {
		return a.home
	}
	return state.Address(a.started) + " " + a.home
}

// Layout saved for this terminal's key, nil for none
func (a *App) windows() *wm.Layout {
	kept, err := fsx.ReadJSON[map[string]wm.Layout](a.layoutsPath())
	if err != nil {
		log.Warn().Err(err).Msg("The windows of the last run could not be read")
		return nil
	}
	layout, ok := kept[a.layoutKey()]
	if !ok {
		return nil
	}
	return &layout
}

// Saves the layout under this terminal's key, leaving the others; called on every change and at quit
func (a *App) keepWindows(layout wm.Layout) {
	err := fsx.UpdateJSON(a.layoutsPath(), 0o600, func(kept *map[string]wm.Layout) error {
		if *kept == nil {
			*kept = map[string]wm.Layout{}
		}
		(*kept)[a.layoutKey()] = layout
		return nil
	})
	if err != nil {
		log.Warn().Err(err).Msg("The windows of the app were not kept for the next start")
	}
}

// Saves the layout and hands it to the next run after a reconnect, whatever Reopen windows says
func (a *App) carry(layout wm.Layout) {
	a.keepWindows(layout)
	a.mu.Lock()
	a.carried = &layout
	a.mu.Unlock()
}

// Takes the layout carried over from a reconnect, nil for none
func (a *App) takeCarried() *wm.Layout {
	a.mu.Lock()
	defer a.mu.Unlock()
	carried := a.carried
	a.carried = nil
	return carried
}
