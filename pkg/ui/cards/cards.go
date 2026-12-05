// Package cards has the window manager's cards, which share one environment for the theme, the keys and the settings.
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
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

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

// run runs a command from a step that cannot return one, and sends the command's message to the program.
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
// its chips, and it is empty when the text had no chips.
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

// textWidth returns the text width in a pane w columns wide: the pane less the mark column and its blank on the left, and less the
// scrollbar's rail on the right.
func textWidth(w int) int { return max(w-space.Lead-space.Rail, 1) }

// lineWidth returns the row width in a pane w columns wide, from the mark column to the last text column, which a highlight spans.
func lineWidth(w int) int { return max(w-space.Rail, 1) }

// leadPad is the run of blanks that sets text at a pane's text column.
var leadPad = strings.Repeat(" ", space.Lead)

// ruled is the number of rows that a rule takes between two blocks in a pane, with a gap above it and a gap below it.
const ruled = space.Gap + 1 + space.Gap

// gaps returns the blank rows between two blocks in a pane.
func gaps() []string { return make([]string, space.Gap) }

// emptyView returns the dim text centered in w by h, for a card with nothing to show. The text wraps to a pane's text width, which is
// centered in the pane.
func emptyView(w, h int, text string, t theme.Theme) string {
	return placed(w, h, render.Dim(render.Wrap(text, textWidth(w)), t))
}

// placed returns styled text centered in w by h.
func placed(w, h int, text string) string {
	return lipgloss.Place(w, max(h, 1), lipgloss.Center, lipgloss.Center, text)
}

// footed returns the lines cut or padded to h rows with the foot on the last rows, or only cut to h rows when there is no foot.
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
