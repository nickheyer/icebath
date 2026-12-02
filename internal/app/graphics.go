package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
)

// File in icebath's own folder of what each terminal of this computer was last found to draw and the way images were drawn in it, as its
// windows told it, which the doctor and the report of the installation read; this computer's alone, as backgroundsFile is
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

// The file of what the terminals draw, empty where icebath has no folder
func graphicsPath() string {
	root, _, err := profile.Home()
	if err != nil {
		return ""
	}
	return filepath.Join(root, graphicsFile)
}

// What each terminal of this computer was last found to draw, by the name its record is kept under; none where no window told it or the
// file does not read
func Drawn() map[string]Graphics {
	kept := map[string]Graphics{}
	if path := graphicsPath(); path != "" {
		if data, err := os.ReadFile(path); err == nil {
			json.Unmarshal(data, &kept)
		}
	}
	return kept
}

// Keeps what the window's terminal was found to draw and the way images are drawn in it, for the doctor and the report of the installation
func (a *App) rememberGraphics(report gfx.Report) {
	path := graphicsPath()
	if path == "" {
		return
	}
	a.graphics.Lock()
	defer a.graphics.Unlock()
	kept := Drawn()
	record := Graphics{Report: report, At: time.Now()}
	kept[record.Key()] = record
	if data, err := json.Marshal(kept); err == nil {
		fsx.Write(path, data, 0o600)
	}
}
