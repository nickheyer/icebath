package app

import (
	"path/filepath"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
)

// File storing detected image protocol capabilities per terminal environment for doctor and status reports.
const graphicsFile = "terminal-graphics.json"

// Graphics records the latest image capabilities reported by a terminal window.
type Graphics struct {
	gfx.Report
	At time.Time `json:"at"`
}

// Key returns the storage key combining terminal name, multiplexer layer (tmux/screen), and SSH indicator.
func (g Graphics) Key() string {
	key := g.Terminal
	if key == "" {
		key = "terminal"
	}
	switch {
	case g.Tmux:
		key += " in tmux"
	case g.Screen:
		key += " in screen"
	}
	if g.Remote {
		key += " over ssh"
	}
	return key
}

// graphicsPath returns the path to the terminal graphics file in dir.
func graphicsPath(dir string) string {
	return filepath.Join(dir, graphicsFile)
}

// Drawn reads the saved terminal graphics capability map from dir, returning an empty map if missing or unreadable.
func Drawn(dir string) map[string]Graphics {
	if dir == "" {
		return map[string]Graphics{}
	}
	kept, _ := fsx.ReadJSON[map[string]Graphics](graphicsPath(dir))
	if kept == nil {
		kept = map[string]Graphics{}
	}
	return kept
}

// rememberGraphics persists detected terminal graphics capabilities under a file lock.
func (a *App) rememberGraphics(report gfx.Report) {
	dir := a.hostDir()
	if dir == "" {
		return
	}
	record := Graphics{Report: report, At: time.Now()}
	err := fsx.UpdateJSON(graphicsPath(dir), 0o600, func(kept *map[string]Graphics) error {
		if *kept == nil {
			*kept = map[string]Graphics{}
		}
		(*kept)[record.Key()] = record
		return nil
	})
	if err != nil {
		log.Debug().Err(err).Msg("Failed to save terminal graphics capabilities")
	}
}
