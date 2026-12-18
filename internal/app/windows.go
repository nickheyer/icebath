package app

import (
	"path/filepath"
	"slices"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/state"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// File storing saved window layouts keyed by start profile, server address, and launch folder.
const layoutsFile = "layouts.json"

// layoutsPath returns the path to the layouts file, or empty without a seated host directory.
func (a *App) layoutsPath() string {
	dir := a.hostDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, layoutsFile)
}

// layoutKey returns the global preference layout key for the initial profile and server address.
func (a *App) layoutKey() string {
	if a.started == "" {
		return a.home
	}
	return state.Address(a.started) + " " + a.home
}

// spaceLayoutKey returns the workspace layout key scoped to the launch folder for local runs.
func (a *App) spaceLayoutKey() string {
	key := a.layoutKey()
	if a.away || a.folder == "" {
		return key
	}
	return key + " @ " + filepath.Clean(a.folder)
}

// windows returns the saved layout for the current profile and launch folder, or nil if absent, unseated, or unreadable.
// When no layout exists for the launch folder yet, only global preferences (without another folder's workspaces) are returned.
func (a *App) windows() *wm.Layout {
	return loadWindows(a.layoutsPath(), a.layoutKey(), a.spaceLayoutKey())
}

// loadWindows reads the layout for prefKey/spaceKey from path, falling back to global preferences when spaceKey has no saved workspaces.
func loadWindows(path, prefKey, spaceKey string) *wm.Layout {
	if path == "" {
		return nil
	}
	kept, err := fsx.ReadJSON[map[string]wm.Layout](path)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to load saved window layout")
		return nil
	}
	if spaceKey == prefKey {
		layout, ok := kept[prefKey]
		if !ok {
			return nil
		}
		return &layout
	}
	prefs, hasPrefs := kept[prefKey]
	if space, hasSpace := kept[spaceKey]; hasSpace {
		if hasPrefs {
			space.Ratio = prefs.Ratio
			space.Mode = prefs.Mode
			space.Main = prefs.Main
			space.Recent = slices.Clone(prefs.Recent)
			space.Silenced = prefs.Silenced
		}
		return &space
	}
	if !hasPrefs {
		return nil
	}
	only := prefs.Preferences()
	return &only
}

// keepWindows persists global preferences under layoutKey and folder-scoped workspaces under spaceLayoutKey.
func (a *App) keepWindows(layout wm.Layout) {
	saveWindows(a.layoutsPath(), a.layoutKey(), a.spaceLayoutKey(), layout)
}

// saveWindows writes global preferences under prefKey and full workspaces under spaceKey (or just prefKey when identical).
func saveWindows(path, prefKey, spaceKey string, layout wm.Layout) {
	if path == "" {
		return
	}
	err := fsx.UpdateJSON(path, 0o600, func(kept *map[string]wm.Layout) error {
		if *kept == nil {
			*kept = map[string]wm.Layout{}
		}
		if spaceKey == prefKey {
			(*kept)[prefKey] = layout
			return nil
		}
		(*kept)[prefKey] = layout.Preferences()
		(*kept)[spaceKey] = layout
		return nil
	})
	if err != nil {
		log.Warn().Err(err).Msg("Failed to save window layout")
	}
}

// carry saves layout and retains it in memory for the next Run after a reconnect, with panes, the cards that live on in the window
// that Run opens (tui.Kit.Carry).
func (a *App) carry(layout wm.Layout, panes map[string]wm.Card) {
	a.keepWindows(layout)
	a.mu.Lock()
	a.carried, a.panes = &layout, panes
	a.mu.Unlock()
}

// takeCarried returns and clears the in-memory layout carried across a reconnect and the cards that came with it, or nil if none.
func (a *App) takeCarried() (*wm.Layout, map[string]wm.Card) {
	a.mu.Lock()
	defer a.mu.Unlock()
	carried, panes := a.carried, a.panes
	a.carried, a.panes = nil, nil
	return carried, panes
}
