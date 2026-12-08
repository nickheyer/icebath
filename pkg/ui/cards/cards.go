// Package cards has the window manager's cards, which share one environment for the theme, the keys and the settings.
package cards

import (
	"context"
	"image/color"
	"strings"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wheel"
)

// wheelStep turns a vertical MouseWheelMsg into a signed row delta through w.
func wheelStep(w **wheel.Wheel, msg tea.MouseWheelMsg) int {
	dir := 0
	switch msg.Button {
	case tea.MouseWheelUp:
		dir = -1
	case tea.MouseWheelDown:
		dir = 1
	default:
		return 0
	}
	if *w == nil {
		*w = wheel.New()
	}
	return (*w).Step(dir, msg.Mod&(tea.ModCtrl|tea.ModShift|tea.ModAlt) != 0, time.Now())
}

// DefaultScrollback is the number of scrollback rows a terminal window keeps when no setting gives a count.
const DefaultScrollback = 10000

// news counts the changes to the cards' content so far. A card drawn again reads its spec again only when the count moved since its last
// read, so a frame that only moves a spinner, or that draws a card again beside another card, reads and measures nothing.
var news atomic.Uint64

// Stir counts a change to the cards' content, so each card reads its content again the next time it is drawn. The cards count every message
// they take except their own cursor and scroll moves. Another package calls it when it changes the cards' content on a message that no card
// in this package takes.
func Stir() { news.Add(1) }

// look is what a theme paints with, in a comparable form, so a card that keeps its drawing knows to draw again after the theme changed. It
// has the theme's name and serial, which changes when a style is loaded again under the same name, its colors, its border and its glyph
// set, known by the set's spinner frames.
type look struct {
	id     theme.ID
	plain  bool
	colors [12]color.Color
	border lipgloss.Border
	marks  *string
}

// lookOf returns the theme's look, to compare with an earlier drawing's look.
func lookOf(t theme.Theme) look {
	l := look{id: t.ID(), plain: t.Plain, border: t.Border,
		colors: [12]color.Color{t.Bg, t.Surface, t.Text, t.TextDim, t.Steel, t.SteelBright, t.Ghost, t.Accent, t.Ice, t.Pulse, t.Alive, t.Alarm}}
	if len(t.Glyphs.Spinner) > 0 {
		l.marks = &t.Glyphs.Spinner[0]
	}
	return l
}

// Setting names that the cards read from the environment
const (
	// TerminalShell is the command line that a terminal window starts. Empty means the system shell.
	TerminalShell = "terminal_shell"
	// TerminalScrollback is the number of scrollback rows a terminal window keeps.
	TerminalScrollback = "terminal_scrollback"
	// StashReturn says whether the last stashed message returns to the prompt after the next line is sent, true or false.
	StashReturn = "prompt_stash_return"
	// FoldLines and FoldCharacters are the line and character counts at which a paste folds into a prompt chip, as whole numbers. Zero
	// turns that limit off.
	FoldLines      = "prompt_fold_lines"
	FoldCharacters = "prompt_fold_characters"
)

// Env is the live state that every card can read. A nil member is a part that the app did not build.
type Env struct {
	Theme theme.Theme
	Keys  *keys.Map
	// Ctx lives as long as the app
	Ctx context.Context
	// Settings returns the app's setting values by name, empty while unset
	Settings func() map[string]string
	// WorkDir returns the active session's working folder, Root while unset
	WorkDir func() string
	// ProjectDir is the folder that exports and the shell fallback use
	ProjectDir string
	// Root is the project root for this instance's sessions
	Root string
	// Version is the program's version, passed to terminal window shells
	Version string
	// Styles has this app's styles: the kit's styles and the styles from the profile and its extensions, kept for this app only
	Styles *theme.Set
	// ShellEnv returns extra KEY=value variables for terminal window shells, on top of this process's variables, such as the window's folder
	// and profile when the shell starts, so an icebath started in that shell works on the same profile. It is nil when there are none.
	ShellEnv func() []string
	// Graphics is the probed terminal graphics: what the terminal draws, its cell size, and the shared picture element that every card
	// draws pictures with (gfx.Picture)
	Graphics *gfx.Terminal
	// Send passes a message to the program from outside its update loop
	Send func(tea.Msg)
	// Screen returns the terminal's size in cells, which sets the inset beside every vertical line. It is nil before the app has a screen
	Screen func() (cols, rows int)
}

// InsetX returns the number of blank columns between a vertical line and the content beside it on this terminal, the same inset that the
// window manager keeps inside a frame's border. A card sets every vertical line inside it, and every two framed boxes side by side, this
// many columns apart from their neighbors. It is space.InsetX while the terminal's size is unknown.
func (e *Env) InsetX() int {
	if e == nil || e.Screen == nil {
		return space.InsetX
	}
	cols, _ := e.Screen()
	if cols <= 0 {
		return space.InsetX
	}
	return space.InsetXAt(cols)
}

// Shell returns the program that a terminal window starts: the command line in the settings, otherwise the system shell, which is found on
// the disk the first time it is needed.
func (e *Env) Shell() term.Command {
	if own, named := e.OwnShell(); named {
		return own
	}
	return term.DefaultShell()
}

// OwnShell returns the command line in the settings for a terminal window to start, and false when the settings have no readable command
// line. It reads nothing from the disk, so a card calls it on the UI loop and finds the system shell elsewhere.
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

// run runs a command from a step that cannot return a command, and sends the command's message to the program.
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

// Attachment is an image file attached to a message.
type Attachment struct {
	Path      string
	MediaType string
	Data      []byte
}

// SubmitMsg is the input that a session composer sends to its agent. Text has every paste chip expanded. Shown is the text as typed, with
// its chips, and it is empty when the text has no chips.
type SubmitMsg struct {
	Session     string
	Text        string
	Shown       string
	Attachments []Attachment
}

// CommandMsg is a slash command that a session composer parsed.
type CommandMsg struct {
	Session string
	Name    string
	Args    string
}

// SettingChangedMsg is a setting that the app applied, sent to every card so the cards showing it follow.
type SettingChangedMsg struct {
	Key   string
	Value string
}

// ShedMsg says that the process nears its memory limit. It is sent to every card, so each card drops the drawings it keeps for another
// size, and with All every drawing it keeps, and draws them again when they show next.
type ShedMsg struct {
	All bool
}

// listMove returns the cursor's row after a list movement action, among n rows with page rows visible.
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

// litEdge is the number of blank columns after a pane's last text column and before the scrollbar's rail. A highlighted row spans them,
// so the text inside a highlight has the same blank after it as the blank between the mark column and the text, and the highlight ends a
// rail's blank column away from the scrollbar.
const litEdge = space.Lead - space.Mark

// textLeast is the narrowest text column: the two cells that a wide character takes, so wrapped text never runs past its column.
// paneLeast is the narrowest pane that shows text: the mark column and its blank, the narrowest text column, the blank after it and the
// rail. A narrower pane shows nothing, because the text would have to give up a blank that sets it off a line.
const (
	textLeast = 2
	paneLeast = space.Lead + textLeast + litEdge + space.Rail
)

// Pane layout from left to right, the same in every card: the mark column, a blank, the text, litEdge blank columns, and the scrollbar's
// rail, which is a blank column and the bar. A pane narrower than paneLeast stays blank.

// textWidth returns the text width in a pane w columns wide: the pane less the mark column and its blank on the left, and less the blank
// after the text and the scrollbar's rail on the right.
func textWidth(w int) int { return max(w-space.Lead-litEdge-space.Rail, 1) }

// lineWidth returns the row width in a pane w columns wide, from the mark column over the blank after the last text column. A highlighted
// row spans this width, so its edge stays a rail's blank column away from the scrollbar.
func lineWidth(w int) int { return max(w-space.Rail, 1) }

// leadPad is the run of blanks that sets text at a pane's text column, and edgePad is the run of blanks after the last text column.
var (
	leadPad = strings.Repeat(" ", space.Lead)
	edgePad = strings.Repeat(" ", litEdge)
)

// lined returns one row of text in a pane w columns wide: set at the text column, padded to the last text column and followed by the blank
// after it. The card wraps the text to the text width first.
func lined(text string, w int) string {
	return leadPad + render.Fit(text, textWidth(w)) + edgePad
}

// narrow reports whether a pane w columns wide is too narrow to show text with its blanks, so the card shows nothing.
func narrow(w int) bool { return w < paneLeast }

// blank returns h empty rows, which a pane too narrow for text shows.
func blank(h int) string { return strings.Repeat("\n", max(h-1, 0)) }

// markLead returns a glyph in the mark column and the blank after it, both painted, so the text after them starts at the text column. A
// glyph wider than the mark column, which only a style file can set, is left out so the text never moves.
func markLead(glyph string, paint func(string) string) string {
	if ansi.StringWidth(glyph) > space.Mark {
		glyph = ""
	}
	return paint(padRight(glyph, space.Lead))
}

// dimmed returns text in the dim color, which stays dim after each reset that ends a styled part inside the text. Every card shows the
// intro lines above its content this way.
func dimmed(text string, t theme.Theme) string {
	return render.Paint(lipgloss.NewStyle().Foreground(t.TextDim), text)
}

// ruled is the number of rows that a rule takes between two blocks in a pane, with a gap above it and a gap below it.
const ruled = space.Gap + 1 + space.Gap

// gaps returns the blank rows between two blocks in a pane.
func gaps() []string { return make([]string, space.Gap) }

// emptyView returns the dim text centered in w by h, for a card with nothing to show.
func emptyView(w, h int, text string, t theme.Theme) string {
	return placed(w, h, render.Dim(text, t))
}

// placed returns styled text centered in the text area of a pane w columns wide and h rows tall, the box every card centers an empty state
// or a spinner in: from the text column to the last text column. The text wraps to that width, and each of its lines is centered on its
// own. An odd blank column goes to the right of a line, and an odd blank row goes under the text. A pane too narrow for text stays blank.
func placed(w, h int, text string) string {
	if narrow(w) {
		return blank(h)
	}
	tw := textWidth(w)
	lines := strings.Split(lipgloss.Place(tw, max(h, 1), lipgloss.Center, lipgloss.Center, render.Wrap(text, tw)), "\n")
	for i, line := range lines {
		lines[i] = leadPad + line
	}
	return strings.Join(lines, "\n")
}

// footRows is the number of rows that a hub, and a list or a page standing alone, keeps along its bottom for its foot: a gap, then one
// row of text.
const footRows = space.Gap + 1

// footBody returns the body's rows in a view h rows tall that keeps keep rows for its foot: the rows above the kept rows, and one at least.
// A view too short for its kept rows and a body row comes out taller than h, and the window around it scrolls it, so the kept rows never
// cover the body.
func footBody(h, keep int) int { return max(h-keep, min(h, 1)) }

// footOf returns the foot's rows in a view h rows tall that keeps keep rows for its foot: a gap and the text from the kept rows' top, with
// the kept rows after the text blank, and only blank rows while there is no text. Text that is there for a moment, such as a question,
// and needs more rows than the kept ones grows upward over the body's last rows, without laying the body out again. A foot without room
// for its gap and its text beside the body's first row drops the gap, and a foot taller than that keeps every row, so the view comes out
// taller than its rows and the window around it scrolls them.
func footOf(said []string, h, keep int) []string {
	foot := make([]string, 0, max(keep, space.Gap+len(said)))
	if len(said) > 0 {
		foot = append(append(foot, gaps()...), said...)
		if len(foot) > max(h-1, keep) {
			foot = foot[space.Gap:]
		}
	}
	for len(foot) < keep {
		foot = append(foot, "")
	}
	return foot
}

// footSight returns the body rows that a foot rows tall leaves in sight in a view h rows tall: the rows above the foot, and the body's first
// row at least.
func footSight(h, foot int) int { return max(h-foot, min(h, 1)) }

// footed returns the body's lines over the foot in a view h rows tall, and the number of body rows that the foot leaves in sight. The body
// was laid out for the rows above the keep rows kept for the foot. It is cut or padded to the rows in sight, so a foot that grows over its
// last rows covers them without moving any row above. A body laid out for more rows than the view has keeps them all above the foot, and
// so does the body's first row under a foot taller than the view: the view then comes out taller than h, and the window around it scrolls
// it. A view without a foot has no kept rows and no text.
func footed(lines, said []string, h, keep int) (string, int) {
	h = max(h, 0)
	foot := footOf(said, h, min(keep, h))
	sight := footSight(h, len(foot))
	if body := h - min(keep, h); len(lines) > body {
		sight = len(lines)
	}
	out := make([]string, 0, h)
	out = append(out, lines[:min(len(lines), sight)]...)
	for len(out) < sight {
		out = append(out, "")
	}
	return strings.Join(append(out, foot...), "\n"), sight
}
