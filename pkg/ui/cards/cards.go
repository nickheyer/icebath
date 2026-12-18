// Package cards provides window-manager cards sharing one environment for themes, keys, and settings.
package cards

import (
	"context"
	"image/color"
	"math"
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
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// wheelStep converts a vertical MouseWheelMsg into a signed row delta through w.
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

// news increments on card content changes so cards only re-read their specs when content has changed.
var news atomic.Uint64

// Stir increments the global card content counter so cards re-read their content on the next draw.
func Stir() { news.Add(1) }

// look captures comparable theme attributes so cached cards re-render when the active theme changes.
type look struct {
	id     theme.ID
	plain  bool
	colors [12]color.Color
	border lipgloss.Border
	marks  *string
}

// lookOf returns the comparable theme snapshot for t.
func lookOf(t theme.Theme) look {
	l := look{id: t.ID(), plain: t.Plain, border: t.Border,
		colors: [12]color.Color{t.Bg, t.Surface, t.Text, t.TextDim, t.Steel, t.SteelBright, t.Ghost, t.Accent, t.Ice, t.Pulse, t.Alive, t.Alarm}}
	if len(t.Glyphs.Spinner) > 0 {
		l.marks = &t.Glyphs.Spinner[0]
	}
	return l
}

// Setting keys read by cards from Env.Settings.
const (
	// TerminalShell is the shell command line started by a terminal window; empty uses the system shell.
	TerminalShell = "terminal_shell"
	// TerminalScrollback is the scrollback row limit for a terminal window.
	TerminalScrollback = "terminal_scrollback"
	// StashReturn controls whether the last stashed prompt returns after sending the next line ("true" or "false").
	StashReturn = "prompt_stash_return"
	// FoldLines and FoldCharacters are the integer thresholds at which a paste collapses into a prompt chip; 0 disables the limit.
	FoldLines      = "prompt_fold_lines"
	FoldCharacters = "prompt_fold_characters"
)

// Env provides live environment state shared across cards. Nil fields indicate unconfigured capabilities.
type Env struct {
	Theme theme.Theme
	Keys  *keys.Map
	// Ctx lives for the lifetime of the application.
	Ctx context.Context
	// Settings returns the current application settings map, or empty when unset.
	Settings func() map[string]string
	// WorkDir returns the active session's working directory, falling back to Root when unset.
	WorkDir func() string
	// ProjectDir is the default directory used for exports and shell fallback.
	ProjectDir string
	// Root is the project root for this instance's sessions.
	Root string
	// Version is the binary version passed to terminal shells.
	Version string
	// Styles contains built-in kit styles plus styles loaded from the profile and its extensions.
	Styles *theme.Set
	// ShellEnv returns extra KEY=value environment variables for terminal shells (such as window directory and profile), or nil.
	ShellEnv func() []string
	// Graphics provides probed terminal graphics capabilities and the shared gfx.Picture renderer.
	Graphics *gfx.Terminal
	// Send dispatches a Bubble Tea message from outside the update loop.
	Send func(tea.Msg)
	// Screen returns the terminal dimensions in cells to compute horizontal insets, or is nil before initialization.
	Screen func() (cols, rows int)
	// Elsewhere reports whether the window is connected to a remote server, disabling local filesystem completion for server-side path
	// fields (Field.Served).
	Elsewhere bool
}

// InsetX returns the horizontal margin in columns next to vertical borders, matching space.InsetX when screen size is unknown.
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

// Shell returns the configured terminal shell command, falling back to the system default shell.
func (e *Env) Shell() term.Command {
	if own, named := e.OwnShell(); named {
		return own
	}
	return term.DefaultShell()
}

// OwnShell parses the configured TerminalShell command without touching disk, returning false if unset or invalid.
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

// run executes cmd asynchronously and forwards its resulting message via Env.Send.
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

// key returns the formatted keybinding string for action id.
func (e *Env) key(id string) string { return e.Keys.Reach(id) }

// Attachment is an image file attached to a submitted message.
type Attachment struct {
	Path      string
	MediaType string
	Data      []byte
}

// SubmitMsg is emitted by Composer on submit; Text has expanded paste chips, while Shown preserves chip labels if present.
type SubmitMsg struct {
	Session     string
	Text        string
	Shown       string
	Attachments []Attachment
}

// CommandMsg represents a parsed slash command submitted from Composer.
type CommandMsg struct {
	Session string
	Name    string
	Args    string
}

// SettingChangedMsg notifies cards that an application setting value changed.
type SettingChangedMsg struct {
	Key   string
	Value string
}

// ShedMsg signals memory pressure; cards drop off-size caches (or all caches when All is true).
type ShedMsg struct {
	All bool
}

// listMove computes the next cursor index for a list navigation action over n items with page visible rows.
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

// litEdge is the trailing padding after text before the scrollbar rail, matching the leading gap inside highlights.
const litEdge = space.Lead - space.Mark

// textLeast is the minimum 2-cell width for wide glyphs; paneLeast is the minimum pane width including margins and rail.
const (
	textLeast = 2
	paneLeast = space.Lead + textLeast + litEdge + space.Rail
)

// Standard horizontal pane layout: mark column, gap, text, litEdge padding, and scrollbar rail.

// textWidth returns the available text width inside a pane of w columns.
func textWidth(w int) int { return max(w-space.Lead-litEdge-space.Rail, 1) }

// lineWidth returns the highlight width in a w-column pane, stopping short of the scrollbar rail.
func lineWidth(w int) int { return max(w-space.Rail, 1) }

// leadPad and edgePad are blank padding strings for left and right text margins, space.Lead and litEdge columns wide.
const (
	leadPad = "  "
	edgePad = " "
)

// lined formats a single row of text padded to fit a w-column pane.
func lined(text string, w int) string {
	return leadPad + render.Fit(text, textWidth(w)) + edgePad
}

// narrow reports whether w is narrower than paneLeast.
func narrow(w int) bool { return w < paneLeast }

// blank returns h empty lines for panes too narrow to render text.
func blank(h int) string { return strings.Repeat("\n", max(h-1, 0)) }

// markLead paints a glyph in the mark column plus trailing padding, omitting glyphs wider than space.Mark.
func markLead(glyph string, paint func(string) string) string {
	if ansi.StringWidth(glyph) > space.Mark {
		glyph = ""
	}
	return paint(padRight(glyph, space.Lead))
}

// dimmed applies the dim foreground color across internal style resets.
func dimmed(text string, t theme.Theme) string {
	return render.Paint(lipgloss.NewStyle().Foreground(t.TextDim), text)
}

// ruled is the row height of a horizontal divider with surrounding gaps.
const ruled = space.Gap + 1 + space.Gap

// gaps returns blank spacer rows separating vertical blocks.
func gaps() []string { return make([]string, space.Gap) }

// emptyView renders centered, dimmed empty-state text in a w by h pane.
func emptyView(w, h int, text string, t theme.Theme) string {
	return placed(w, h, render.Dim(text, t))
}

// placed centers wrapped text horizontally and vertically within a w by h pane's text area.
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

// footRows is the default footer height reserved by hubs and standalone lists or pages.
const footRows = space.Gap + 1

// footBody returns the body row budget above a keep-row footer, ensuring at least one body row when h > 0.
func footBody(h, keep int) int { return max(h-keep, min(h, 1)) }

// footOf builds footer rows above a view bottom; temporary tall content expands upward over the last body rows without relayout.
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

// allText is the run of a row that is text from edge to edge. The window manager cuts it to the width of the view.
var allText = wm.Span{From: 0, To: math.MaxInt}

// sweepsOf appends the runs of text in row y of c's last view: those it tells, or the whole row for a card that is all text.
func sweepsOf(c wm.Card, y int, spans []wm.Span) []wm.Span {
	if s, ok := c.(wm.Sweepable); ok {
		return s.Sweeps(y, spans)
	}
	return append(spans, allText)
}

// footSight returns the number of body rows remaining visible above a footer of height foot.
func footSight(h, foot int) int { return max(h-foot, min(h, 1)) }

// footed combines body lines with footer rows for a view of height h, returning the rendered string and visible body row count.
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
