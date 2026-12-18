package status

import (
	"cmp"
	"context"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/app"
	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/display"
	"github.com/nickheyer/icebath/v2/pkg/pictures"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/tty"
)

// Status section metadata for the terminal app report.
const (
	Section = "app"
	title   = "This app"
	order   = 135
)

type report struct{}

// Register registers the section as one about this window's own terminal, so a window attached to another process's server builds
// it itself when that server asks (status.Window).
func Register(host *status.Status) {
	host.Register(status.Window(report{}))
}

// Sections reports keybindings, process name, notification settings, and image rendering status.
func (report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	bound, refused, changed, err := app.Shortcuts(cfg)
	if err != nil {
		return []status.Section{{Name: Section, Title: title, Order: order, Rows: []status.Row{{Label: "Shortcuts", Value: "Unreadable",
			Mark: status.Bad, Notes: []string{strs.Full(err.Error())}}}}}
	}
	leader := status.Row{Label: "Leader key", Value: bound.Display(keys.LeaderID)}
	switch wait := cfg.GetDuration(appconfig.LeaderWait); {
	case leader.Value == "":
		leader.Mark = status.Warn
		leader.Notes = []string{"Leader shortcuts are unreachable. Bind a leader key with /keys leader."}
	case wait > 0:
		leader.Value += ", times out after " + wait.Round(time.Millisecond).String()
	default:
		leader.Value += ", no timeout"
	}
	shortcuts := status.Row{Label: "Shortcuts changed", Value: strs.Count(changed, "shortcut")}
	if len(refused) > 0 {
		shortcuts.Mark = status.Warn
		for _, r := range refused {
			shortcuts.Notes = append(shortcuts.Notes, "Unused shortcut for "+r.Action+": "+r.Why)
		}
	}
	// Message box vi-mode setting.
	vi := status.Row{Label: "Vi keys", Value: "Off", Mark: status.Off}
	if cfg.GetBool(appconfig.Vim) {
		vi = status.Row{Label: "Vi keys", Value: "On", Mark: status.Good}
	}
	return []status.Section{{Name: Section, Title: title, Order: order, Rows: []status.Row{leader, shortcuts, vi, processName(), notifications(cfg),
		images(cfg)}}}
}

// imageLabels maps image rendering config modes to display labels.
var imageLabels = sync.OnceValue(func() map[string]string {
	return map[string]string{pictures.Auto: "Automatic", pictures.Kitty: "Kitty graphics", pictures.Sixel: "Sixel",
		pictures.ITerm: "iTerm2 images", pictures.Blocks: "Text blocks", pictures.Off: "Off"}
})

// drawnWithin bounds how recent a terminal graphics report must be to display.
const drawnWithin = 30 * 24 * time.Hour

// images reports the Images setting and recent per-terminal rendering capabilities.
func images(cfg *config.Config) status.Row {
	mode := gfx.Mode(cfg.GetString(toolsconfig.InlineImages))
	row := status.Row{Label: "Images", Value: imageLabels()[mode]}
	if mode == pictures.Off {
		row.Mark = status.Off
		return row
	}
	drawn := app.Drawn(cfg.Dir())
	for _, key := range slices.Sorted(maps.Keys(drawn)) {
		g := drawn[key]
		if time.Since(g.At) > drawnWithin {
			continue
		}
		at := status.Row{Label: tty.Opening(key), Value: strs.Capital(gfx.WayWords(g.Way)), Notes: []string{g.Why}}
		if len(g.Refused) > 0 {
			at.Mark = status.Warn
			at.Notes = append(at.Notes, "Rejected "+strings.Join(g.Refused, " and ")+" three times consecutively. Disabled until restart.")
		}
		row.Rows = append(row.Rows, at)
	}
	if len(row.Rows) == 0 {
		row.Notes = []string{"No terminal image support reports recorded yet."}
	}
	return row
}

// notifyLabels maps notification settings to display labels.
var notifyLabels = sync.OnceValue(func() map[string]string {
	return map[string]string{display.NotifyAll: "Replies and input", display.NotifyWaiting: "Input only",
		display.NotifyOff: "Off"}
})

// notifications reports the notification setting and detected terminal support.
func notifications(cfg *config.Config) status.Row {
	mode := cmp.Or(cfg.GetString(appconfig.Notify), display.NotifyAll)
	row := status.Row{Label: "Notifications", Value: cmp.Or(notifyLabels()[mode], mode)}
	switch {
	case mode == display.NotifyOff:
		row.Mark = status.Off
		return row
	case os.Getenv("TERM") == "" && os.Getenv("TERM_PROGRAM") == "":
		row.Notes = []string{"Each window sends notifications using its own terminal's format."}
		return row
	}
	terminal := tty.NotifierOf(os.Getenv)
	if terminal.Ignores() {
		row.Mark = status.Warn
		row.Notes = []string{strs.Capital(terminal.Name) + " does not support desktop notifications. Only the bell alerts you."}
		return row
	}
	row.Value += ", as " + terminal.FormName() + " to " + terminal.Name
	if terminal.Tmux {
		row.Notes = []string{"tmux forwards notifications when allow-passthrough is enabled."}
	}
	return row
}

// processName reports the process title or executable name shown by system tools.
func processName() status.Row {
	name, taken := proc.Titled()
	switch {
	case taken && runtime.GOOS == "darwin":
		return status.Row{Label: "Process name", Value: name, Notes: []string{"macOS shows the executable name in ps and top. This title appears in samples and crash reports."}}
	case taken:
		return status.Row{Label: "Process name", Value: name}
	case name == "":
		return status.Row{Label: "Process name", Value: "Unset"}
	}
	program, err := os.Executable()
	if err != nil {
		program = "icebath"
	}
	return status.Row{Label: "Process name", Value: filepath.Base(program),
		Notes: []string{"This system displays the executable name instead, hiding " + name + "."}}
}
