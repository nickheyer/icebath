package app

import (
	"path/filepath"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
)

// File in the settings folder of what each terminal of this computer was last found to draw and the way images were drawn in it, which the
// doctor and the report of the installation read
const graphicsFile = "terminal-graphics.json"

// What a terminal was found to draw as a window of it last told, and when
type Graphics struct {
	gfx.Report
	At time.Time `json:"at"`
}

// Name a terminal's record is kept under: its name, and what stands between it and icebath, which changes what it draws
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

// The file of what the terminals draw, in the settings folder
func graphicsPath(dir string) string {
	return filepath.Join(dir, graphicsFile)
}

// What each terminal of this computer was last found to draw, by the name its record is kept under, as the settings folder keeps it; none
// where no terminal told it or the file does not read
func Drawn(dir string) map[string]Graphics {
	kept, _ := fsx.ReadJSON[map[string]Graphics](graphicsPath(dir))
	if kept == nil {
		kept = map[string]Graphics{}
	}
	return kept
}

// Keeps what the terminal was found to draw and the way images are drawn in it, for the doctor and the report of the installation, under
// the lock of the file so no other terminal's record is lost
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
