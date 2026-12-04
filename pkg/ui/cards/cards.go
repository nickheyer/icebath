// Window manager cards sharing one environment of theme, keys and settings
package cards

import (
	"context"
	"image/color"
	"strings"
	"sync/atomic"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Rows of scrollback a terminal window keeps when no setting names a count
const DefaultScrollback = 10000

// Changes of what cards show counted so far: a card drawn again reads what it shows from its spec again only once the count moved since
// it last read it, so a frame that only moves a spinner or draws a card again beside another reads and measures nothing
var news atomic.Uint64

// Counts a change of what cards show, so each card reads what it shows again the next time it is drawn. The cards count every message they
// take but their own cursor and scroll moving. A card of another package calls it when it changes, on a message no card of this package
// takes, something the cards show
func Stir() { news.Add(1) }

// What a theme paints with, comparable, so a card that keeps what it drew knows to draw it again once the theme changed: its name and the
// serial a style handed in again under that name takes, its colors, its border and its set of marks, known by the spinner frames each set
// comes with
type look struct {
	id     theme.ID
	plain  bool
	colors [12]color.Color
	border lipgloss.Border
	marks  *string
}

// Look of the theme, to compare with the look something was drawn in
func lookOf(t theme.Theme) look {
	l := look{id: t.ID(), plain: t.Plain, border: t.Border,
		colors: [12]color.Color{t.Bg, t.Surface, t.Text, t.TextDim, t.Steel, t.SteelBright, t.Ghost, t.Accent, t.Ice, t.Pulse, t.Alive, t.Alarm}}
	if len(t.Glyphs.Spinner) > 0 {
		l.marks = &t.Glyphs.Spinner[0]
	}
	return l
}

// Names of the settings the cards read from the environment
const (
	// Command line of the program a terminal window starts, the shell of the system when empty
	TerminalShell = "terminal_shell"
	// Rows of scrollback a terminal window keeps
	TerminalScrollback = "terminal_scrollback"
	// Whether the message put aside last comes back into the prompt once the next line is sent, true or false
	StashReturn = "prompt_stash_return"
	// Lines and characters from which a paste folds into a chip of the prompt, as whole numbers, 0 never folding by it
	FoldLines      = "prompt_fold_lines"
	FoldCharacters = "prompt_fold_characters"
)

// Live state every card may read, nil members standing for parts the app did not build
type Env struct {
	Theme theme.Theme
	Keys  *keys.Map
	// Lifetime of the app
	Ctx context.Context
	// Setting values as the app holds them keyed by name, empty while unset
	Settings func() map[string]string
	// Directory the active session works in, Root while unset
	WorkDir func() string
	// Directory exports and the shell fallback use
	ProjectDir string
	// Project root the sessions of this instance belong to
	Root string
	// Version of the program, handed to the shells of terminal windows
	Version string
	// Styles this app draws with: those of the kit and the ones the profile and its extensions bring, kept for this app alone
	Styles *theme.Set
	// Variables the shells of terminal windows run with over this process's own as KEY=value, such as the folder and profile the window runs
	// on as it starts the shell, so an icebath started in one works on the same profile. nil for none
	ShellEnv func() []string
	// Terminal graphics as probed, what the terminal draws and how big its cells are, and the one picture element every card draws a
	// picture with (gfx.Picture)
	Graphics *gfx.Terminal
	// Hands a message to the program from outside its update loop
	Send func(tea.Msg)
}

// Program a terminal window starts: the command line the settings name, otherwise the shell of the system, which is looked for on the disk
// the first time it is asked for
func (e *Env) Shell() term.Command {
	if own, named := e.OwnShell(); named {
		return own
	}
	return term.DefaultShell()
}

// Command line the settings name for a terminal window to start, false when they name none that can be read as one: nothing is read
// from the disk for it, so a card asks it on the UI loop and looks for the shell of the system elsewhere
func (e *Env) OwnShell() (term.Command, bool) {
	if e.Settings == nil {
		return term.Command{}, false
	}
	line := e.Settings()[TerminalShell]
	if line == "" {
		return term.Command{}, false
	}
	words, err := strs.Shell(line)
	if err != nil || len(words) == 0 {
		return term.Command{}, false
	}
	return term.Command{Path: words[0], Args: words[1:]}, true
}

// Runs a command from a step that can hand none back, its message sent to the program
func (e *Env) run(cmd tea.Cmd) {
	if cmd == nil || e.Send == nil {
		return
	}
	go func() {
		if msg := cmd(); msg != nil {
			e.Send(msg)
		}
	}()
}

// key returns the keys that fire the action, spelled for a legend.
func (e *Env) key(id string) string { return e.Keys.Reach(id) }

// Text led by the first key of the action, the text alone while the action is unbound
func (e *Env) keyed(id, text string) string {
	if k := e.key(id); k != "" {
		return k + " " + text
	}
	return text
}

// Image file attached to a message
type Attachment struct {
	Path      string
	MediaType string
	Data      []byte
}

// Input a session composer sends to its agent: the text with every chip of a paste expanded, and as typed with its chips where it held
// any, empty when the text is as typed
type SubmitMsg struct {
	Session     string
	Text        string
	Shown       string
	Attachments []Attachment
}

// Slash command a session composer parsed
type CommandMsg struct {
	Session string
	Name    string
	Args    string
}

// Setting the app applied, sent to every card so those showing it follow
type SettingChangedMsg struct {
	Key   string
	Value string
}

// The memory of the process nears what it may use, sent to every card so each lets go of what it drew and keeps to draw again: what it
// drew for another size, and with All everything it keeps, each drawn again as it shows next
type ShedMsg struct {
	All bool
}

// Row a list movement action leaves the cursor on, among n rows with page rows in view
func listMove(id string, sel, n, page int) int {
	last := max(n-1, 0)
	switch id {
	case "list.down":
		return min(sel+1, last)
	case "list.up":
		return max(sel-1, 0)
	case "list.top":
		return 0
	case "list.bottom":
		return last
	case "list.page.down":
		return min(sel+max(page, 1), last)
	case "list.page.up":
		return max(sel-max(page, 1), 0)
	}
	return sel
}

// Dim text centered in w by h, for a card with nothing to show
func emptyView(w, h int, text string, t theme.Theme) string {
	return placed(w, h, render.Dim(text, t))
}

// Text styled already, centered in w by h
func placed(w, h int, text string) string {
	return lipgloss.Place(w, max(h, 1), lipgloss.Center, lipgloss.Center, text)
}

// Lines cut or padded to h rows with the foot on the last ones, as they are when there is no foot
func footed(lines, foot []string, h int) string {
	if len(foot) == 0 {
		return strings.Join(lines[:min(len(lines), max(h, 0))], "\n")
	}
	room := max(h-len(foot), 0)
	body := lines[:min(len(lines), room)]
	for len(body) < room {
		body = append(body, "")
	}
	return strings.Join(append(body, foot...), "\n")
}
