package app

import (
	"path/filepath"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/state"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// layoutsFile is the file in the settings folder with the window layout for each start profile. icebath reopens a saved layout while
// Reopen windows is on
const layoutsFile = "layouts.json"

// layoutsPath returns the layouts file path
func (a *App) layoutsPath() string {
	return filepath.Join(a.config.Dir(), layoutsFile)
}

// layoutKey returns the key for this terminal layout: the start profile, prefixed with the server address when the terminal started with a
// server on another computer. The key stays the same when the terminal connects to another server
func (a *App) layoutKey() string {
	if a.started == "" {
		return a.home
	}
	return state.Address(a.started) + " " + a.home
}

// windows returns the layout saved under this terminal key, or nil when no layout is saved or the file cannot be read
func (a *App) windows() *wm.Layout {
	kept, err := fsx.ReadJSON[map[string]wm.Layout](a.layoutsPath())
	if err != nil {
		log.Warn().Err(err).Msg("Windows from the last run could not be read")
		return nil
	}
	layout, ok := kept[a.layoutKey()]
	if !ok {
		return nil
	}
	return &layout
}

// keepWindows saves the layout under this terminal key and keeps the layouts for other keys. It is called on every change and at quit
func (a *App) keepWindows(layout wm.Layout) {
	err := fsx.UpdateJSON(a.layoutsPath(), 0o600, func(kept *map[string]wm.Layout) error {
		if *kept == nil {
			*kept = map[string]wm.Layout{}
		}
		(*kept)[a.layoutKey()] = layout
		return nil
	})
	if err != nil {
		log.Warn().Err(err).Msg("Open windows were not saved for the next start")
	}
}

// carry saves the layout and passes it to the next run after a reconnect, regardless of the Reopen windows setting
func (a *App) carry(layout wm.Layout) {
	a.keepWindows(layout)
	a.mu.Lock()
	a.carried = &layout
	a.mu.Unlock()
}

// takeCarried returns and clears the layout carried over from a reconnect, or returns nil when no reconnect carried a layout
func (a *App) takeCarried() *wm.Layout {
	a.mu.Lock()
	defer a.mu.Unlock()
	carried := a.carried
	a.carried = nil
	return carried
}
