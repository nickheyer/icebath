package app

import (
	"path/filepath"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/state"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// File storing saved window layouts keyed by start profile and server address.
const layoutsFile = "layouts.json"

// layoutsPath returns the path to the layouts file.
func (a *App) layoutsPath() string {
	return filepath.Join(a.config.Dir(), layoutsFile)
}

// layoutKey returns the layout storage key for the initial profile and server address.
func (a *App) layoutKey() string {
	if a.started == "" {
		return a.home
	}
	return state.Address(a.started) + " " + a.home
}

// windows returns the saved layout for the current layoutKey, or nil if absent or unreadable.
func (a *App) windows() *wm.Layout {
	kept, err := fsx.ReadJSON[map[string]wm.Layout](a.layoutsPath())
	if err != nil {
		log.Warn().Err(err).Msg("Failed to load saved window layout")
		return nil
	}
	layout, ok := kept[a.layoutKey()]
	if !ok {
		return nil
	}
	return &layout
}

// keepWindows persists the layout under layoutKey while preserving other keys.
func (a *App) keepWindows(layout wm.Layout) {
	err := fsx.UpdateJSON(a.layoutsPath(), 0o600, func(kept *map[string]wm.Layout) error {
		if *kept == nil {
			*kept = map[string]wm.Layout{}
		}
		(*kept)[a.layoutKey()] = layout
		return nil
	})
	if err != nil {
		log.Warn().Err(err).Msg("Failed to save window layout")
	}
}

// carry saves layout and retains it in memory for the next Run after a reconnect.
func (a *App) carry(layout wm.Layout) {
	a.keepWindows(layout)
	a.mu.Lock()
	a.carried = &layout
	a.mu.Unlock()
}

// takeCarried returns and clears the in-memory layout carried across a reconnect, or nil if none.
func (a *App) takeCarried() *wm.Layout {
	a.mu.Lock()
	defer a.mu.Unlock()
	carried := a.carried
	a.carried = nil
	return carried
}
