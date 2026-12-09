package app

import (
	"path/filepath"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
)

// Settings folder file that records, for each terminal on this computer, the image protocols that it was last found to draw and the way
// images were drawn in it. The doctor and the installation report read this file
const graphicsFile = "terminal-graphics.json"

// Graphics is the image support that a window in a terminal last reported for that terminal, and the time of the report
type Graphics struct {
	gfx.Report
	At time.Time `json:"at"`
}

// Key returns the record key for a terminal: the terminal name, plus any tmux, screen or ssh layer between the terminal and icebath,
// because that layer changes what the terminal draws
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

// graphicsPath returns the path to the terminal graphics file in the settings folder
func graphicsPath(dir string) string {
	return filepath.Join(dir, graphicsFile)
}

// Drawn returns the last image support found for each terminal on this computer, keyed by the record name and read from the settings
// folder. It returns an empty map when no terminal reported its support or the file cannot be read
func Drawn(dir string) map[string]Graphics {
	kept, _ := fsx.ReadJSON[map[string]Graphics](graphicsPath(dir))
	if kept == nil {
		kept = map[string]Graphics{}
	}
	return kept
}

// rememberGraphics saves the image support found for the terminal and the way images are drawn in it, for the doctor and the
// installation report. It updates the file under its lock, so no record from another terminal is lost
func (a *App) rememberGraphics(report gfx.Report) {
	record := Graphics{Report: report, At: time.Now()}
	err := fsx.UpdateJSON(graphicsPath(a.config.Dir()), 0o600, func(kept *map[string]Graphics) error {
		if *kept == nil {
			*kept = map[string]Graphics{}
		}
		(*kept)[record.Key()] = record
		return nil
	})
	if err != nil {
		log.Debug().Err(err).Msg("A terminal's image support could not be saved for the doctor")
	}
}
