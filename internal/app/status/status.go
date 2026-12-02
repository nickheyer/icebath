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
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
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
	// The terminal icebath runs in, which /terminal-setup sets up (terminal.go)
	host.Register(terminalRow{})
}

// The keys of the terminal app in the full report: the leader key and how long the keys after it wait, and the shortcuts changed from
// their defaults, those the app leaves out among them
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
		leader.Value, leader.Mark = "None", status.Warn
		leader.Notes = []string{"No key after the leader can be reached. /keys leader gives it a key."}
	case wait > 0:
		leader.Value += ", the keys after it wait " + wait.Round(time.Millisecond).String()
	default:
		leader.Value += ", the keys after it wait for a key"
	}
	shortcuts := status.Row{Label: "Shortcuts changed", Value: strs.Count(changed, "shortcut")}
	if len(refused) > 0 {
		shortcuts.Mark = status.Warn
		for _, r := range refused {
			shortcuts.Notes = append(shortcuts.Notes, "The saved keys of "+r.Action+" are left out. "+r.Why)
		}
	}
	return []status.Section{{Name: Section, Title: title, Order: order, Rows: []status.Row{leader, shortcuts, processName(), notifications(cfg),
		images(cfg)}}}
}

// Words of each value of Images
var imageWords = map[string]string{gfx.ModeAuto: "Automatic", gfx.ModeKitty: "Kitty graphics", gfx.ModeSixel: "Sixel",
	gfx.ModeITerm: "iTerm2 images", gfx.ModeBlocks: "Text blocks", gfx.ModeOff: "Off"}

// How long ago a window told what its terminal draws for the report to say it
const drawnWithin = 30 * 24 * time.Hour

// How images are drawn as Images says, and under it each terminal of this computer a window told of lately: the way it gave and why
func images(cfg *config.Config) status.Row {
	mode := gfx.Mode(cfg.GetString(toolsconfig.InlineImages))
	row := status.Row{Label: "Images", Value: imageWords[mode]}
	if mode == gfx.ModeOff {
		row.Mark = status.Off
		return row
	}
	drawn := app.Drawn()
	for _, key := range slices.Sorted(maps.Keys(drawn)) {
		g := drawn[key]
		if time.Since(g.At) > drawnWithin {
			continue
		}
		at := status.Row{Label: tty.Opening(key), Value: strs.Capital(gfx.WayWords(g.Way)), Notes: []string{g.Why}}
		if len(g.Refused) > 0 {
			at.Mark = status.Warn
			at.Notes = append(at.Notes, "It refused "+strings.Join(g.Refused, " and ")+" images three times in a row, so those are not drawn "+
				"in it until icebath starts again.")
		}
		row.Rows = append(row.Rows, at)
	}
	if len(row.Rows) == 0 {
		row.Notes = []string{"No window has told what its terminal draws yet."}
	}
	return row
}

// Words of each value of Notifications
var notifyWords = map[string]string{tui.NotifyAll: "As replies end and the agent waits", tui.NotifyWaiting: "As the agent waits",
	tui.NotifyOff: "Off"}

// What sends a notification of the desktop, and the form the terminal of this process takes it in; each window's own where this process
// has no terminal
func notifications(cfg *config.Config) status.Row {
	mode := cmp.Or(cfg.GetString(appconfig.Notify), tui.NotifyAll)
	row := status.Row{Label: "Notifications", Value: cmp.Or(notifyWords[mode], mode)}
	switch {
	case mode == tui.NotifyOff:
		row.Mark = status.Off
		return row
	case os.Getenv("TERM") == "" && os.Getenv("TERM_PROGRAM") == "":
		row.Notes = []string{"Each window sends them in the form its own terminal takes."}
		return row
	}
	terminal := tty.NotifierOf(os.Getenv)
	if terminal.Ignores() {
		row.Mark = status.Warn
		row.Notes = []string{strs.Capital(terminal.Name) + " shows none a program asks for, so only the bell tells you."}
		return row
	}
	row.Value += ", as " + terminal.FormName() + " to " + terminal.Name
	if terminal.Tmux {
		row.Notes = []string{"tmux passes them on while its allow-passthrough option is on."}
	}
	return row
}

// What ps and top call the process that reports, as it named itself, or the name of its program file where the system names a process by
// nothing else
func processName() status.Row {
	name, taken := proc.Titled()
	switch {
	case taken && runtime.GOOS == "darwin":
		return status.Row{Label: "Process name", Value: name, Notes: []string{"macOS shows the program file's name in ps and top; the name " +
			"is the thread's, which samples and crash reports show."}}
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
		Notes: []string{"This system names a process after its program file, so the name " + name + " shows nowhere."}}
}
