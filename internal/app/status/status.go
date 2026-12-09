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

// Section of the report that says how the terminal app is set up, after Safety and before the settings changed
const (
	Section = "app"
	title   = "This app"
	order   = 135
)

type report struct{}

func Register(host *status.Status) {
	host.Register(report{})
}

// Lists the terminal app's keys in the full report: the leader key, the wait for the keys after it, the shortcuts changed from their
// defaults, including the changed shortcuts the app leaves out, and whether the message box edits with vi keys
func (report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	bound, refused, changed, err := app.Shortcuts(cfg)
	if err != nil {
		return []status.Section{{Name: Section, Title: title, Order: order, Rows: []status.Row{{Label: "Shortcuts", Value: "Can't be read",
			Mark: status.Bad, Notes: []string{strs.Full(err.Error())}}}}}
	}
	leader := status.Row{Label: "Leader key", Value: bound.Display(keys.LeaderID)}
	switch wait := cfg.GetDuration(appconfig.LeaderWait); {
	case leader.Value == "":
		leader.Mark = status.Warn
		leader.Notes = []string{"Leader shortcuts can't be used. Give the leader a key with /keys leader."}
	case wait > 0:
		leader.Value += ", times out after " + wait.Round(time.Millisecond).String()
	default:
		leader.Value += ", no timeout"
	}
	shortcuts := status.Row{Label: "Shortcuts changed", Value: strs.Count(changed, "shortcut")}
	if len(refused) > 0 {
		shortcuts.Mark = status.Warn
		for _, r := range refused {
			shortcuts.Notes = append(shortcuts.Notes, "The saved shortcut for "+r.Action+" is not used. "+r.Why)
		}
	}
	// Vi keys in the message box of the session and room windows
	vi := status.Row{Label: "Vi keys", Value: "Off", Mark: status.Off}
	if cfg.GetBool(appconfig.Vim) {
		vi = status.Row{Label: "Vi keys", Value: "On", Mark: status.Good}
	}
	return []status.Section{{Name: Section, Title: title, Order: order, Rows: []status.Row{leader, shortcuts, vi, processName(), notifications(cfg),
		images(cfg)}}}
}

// Words for each Images value
var imageWords = map[string]string{pictures.Auto: "Automatic", pictures.Kitty: "Kitty graphics", pictures.Sixel: "Sixel",
	pictures.ITerm: "iTerm2 images", pictures.Blocks: "Text blocks", pictures.Off: "Off"}

// How long ago a window told what its terminal draws for the report to say it
const drawnWithin = 30 * 24 * time.Hour

// Reports how images are drawn under the Images setting. Below it comes each terminal on this computer that a window reported lately,
// with the drawing method and the reason
func images(cfg *config.Config) status.Row {
	mode := gfx.Mode(cfg.GetString(toolsconfig.InlineImages))
	row := status.Row{Label: "Images", Value: imageWords[mode]}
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
			at.Notes = append(at.Notes, "It refused "+strings.Join(g.Refused, " and ")+" images three times in a row, so icebath does not "+
				"draw those in it until it restarts.")
		}
		row.Rows = append(row.Rows, at)
	}
	if len(row.Rows) == 0 {
		row.Notes = []string{"No window has reported its terminal's image support yet."}
	}
	return row
}

// Words for each Notifications value
var notifyWords = map[string]string{display.NotifyAll: "Replies and input", display.NotifyWaiting: "Input only",
	display.NotifyOff: "Off"}

// Reports which events send a desktop notification, and the sequence form this process's terminal accepts. When this process has no
// terminal, each window uses the form for its own terminal
func notifications(cfg *config.Config) status.Row {
	mode := cmp.Or(cfg.GetString(appconfig.Notify), display.NotifyAll)
	row := status.Row{Label: "Notifications", Value: cmp.Or(notifyWords[mode], mode)}
	switch {
	case mode == display.NotifyOff:
		row.Mark = status.Off
		return row
	case os.Getenv("TERM") == "" && os.Getenv("TERM_PROGRAM") == "":
		row.Notes = []string{"Each window sends them in the format its terminal supports."}
		return row
	}
	terminal := tty.NotifierOf(os.Getenv)
	if terminal.Ignores() {
		row.Mark = status.Warn
		row.Notes = []string{strs.Capital(terminal.Name) + " does not show program notifications, so only the bell alerts you."}
		return row
	}
	row.Value += ", as " + terminal.FormName() + " to " + terminal.Name
	if terminal.Tmux {
		row.Notes = []string{"tmux forwards them while its allow-passthrough option is on."}
	}
	return row
}

// Name that ps and top show for the reporting process: the title it gave itself, or its program file name on a system that shows
// nothing else
func processName() status.Row {
	name, taken := proc.Titled()
	switch {
	case taken && runtime.GOOS == "darwin":
		return status.Row{Label: "Process name", Value: name, Notes: []string{"macOS shows the program file's name in ps and top. This name " +
			"appears in samples and crash reports."}}
	case taken:
		return status.Row{Label: "Process name", Value: name}
	case name == "":
		return status.Row{Label: "Process name", Value: "Not named yet"}
	}
	program, err := os.Executable()
	if err != nil {
		program = "icebath"
	}
	return status.Row{Label: "Process name", Value: filepath.Base(program),
		Notes: []string{"This system shows the program file's name instead, so " + name + " is not visible."}}
}
