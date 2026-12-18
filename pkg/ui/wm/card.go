// Package wm is a tiling window manager for terminal cards with workspaces, floating dialogs, a command palette and spring motion.
package wm

import (
	"encoding/json"
	"slices"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Card is a UI panel managed, framed, and updated by the window manager.
type Card interface {
	Title() string
	Init() tea.Cmd
	Update(tea.Msg) (Card, tea.Cmd)
	View(width, height int) string
}

// Keyed gives a card a stable identity so opening it twice focuses the existing instance.
type Keyed interface {
	Key() string
}

// Glypher is a card with an icon shown before its title.
type Glypher interface {
	Glyph() string
}

// Statuser is a card with a short trailer at the right end of its top edge.
type Statuser interface {
	Status() string
}

// Titled provides progressively shorter title variants so the frame can pick the longest one that fits without truncation.
type Titled interface {
	// Titles returns title variants from longest to shortest, starting with Card.Title.
	Titles() []string
}

// titleForms returns a card's title variants from longest to shortest, or nil if untitled.
func titleForms(c Card) []string {
	if t, ok := c.(Titled); ok {
		if forms := t.Titles(); len(forms) > 0 && forms[0] != "" {
			return forms
		}
		return nil
	}
	if title := c.Title(); title != "" {
		return []string{title}
	}
	return nil
}

// Liner supplies a top-border status line (current activity and facts) beside the title.
type Liner interface {
	Line() Line
}

// Line stores top-border status text: Doing (current activity) and Facts. Facts render on the border only when Doing, all facts, and the
// longest title fit together; otherwise a FactsHolder renders them inside its body, and clicking them fires Action.
type Line struct {
	Doing  string
	Facts  []string
	Action string
}

// FactsHolder is a Liner that renders facts in its body when they do not fit on the top border. FactsInside receives fit=true when all
// facts fit on the border.
type FactsHolder interface {
	Liner
	FactsInside(w int, fit bool) (inside, changed bool)
}

// Cursorer is a card that places the terminal cursor relative to its content origin.
type Cursorer interface {
	Cursor() *tea.Cursor
}

// Sized is a card that declares its content size: the size it opens with when floating, and the minimum useful size when tiled.
type Sized interface {
	MinSize() (w, h int)
}

// Selectable is a card with content that the user can sweep with the mouse to copy text.
type Selectable interface {
	Selectable() bool
}

// Span is a run of cells [From, To) in one row of a card's content.
type Span struct{ From, To int }

// Cut returns spans, the runs of one row in order from the left, without the cells [from, to). It works in place.
func Cut(spans []Span, from, to int) []Span {
	if from >= to {
		return spans
	}
	for i, s := range spans {
		if s.From < from && s.To > to {
			// A cut inside one run leaves a piece of it on each side, and touches no other run.
			spans = slices.Insert(spans, i+1, Span{to, s.To})
			spans[i].To = from
			return spans
		}
	}
	out := spans[:0]
	for _, s := range spans {
		switch {
		case s.To <= from || s.From >= to:
			out = append(out, s)
		case s.From < from:
			out = append(out, Span{s.From, from})
		case s.To > to:
			out = append(out, Span{to, s.To})
		}
	}
	return out
}

// Sweepable is a Selectable card whose content holds more than text. Sweeps appends to spans the runs of cells in row y of the
// card's last view that hold text, left to right, and returns the result. The cells outside them are furniture, such as a scrollbar,
// a margin, a marker or a header: a sweep neither highlights nor copies them. Runs apart from one another in a row are separate
// columns of text, and a sweep keeps to the column it began in. A run may reach past the last column of the view, which cuts it
// short. A card that is not Sweepable is all text.
type Sweepable interface {
	Sweeps(y int, spans []Span) []Span
}

// Swept is one row of a SweepScroller's text: what it says, and the run of its cells that hold text. A row of furniture has an empty
// run.
type Swept struct {
	Text string
	Span
}

// SweepScroller supports auto-scrolling text while dragging a mouse selection past the viewport edge.
type SweepScroller interface {
	// SweepArea returns the top and exclusive bottom viewport rows for scrollable text.
	SweepArea() (top, bottom int)
	// SweepScroll scrolls the text by rows (negative upward) and returns the actual delta.
	SweepScroll(rows int) int
	// SweepRows returns rows [from, to] of the scrollable text. Rows count like content rows, so a row of SweepArea is the row
	// shown there, and they run on above and below it to the rows scrolled out of view. A row past either end of the text is empty.
	SweepRows(from, to int) []Swept
}

// Grabber handles pointer capture for interactive controls such as scrollbar thumbs instead of starting text selection.
type Grabber interface {
	Grabs(x, y int) bool
}

// Hoverer highlights controls under the pointer (receiving (-1, -1) on exit) and returns true when a redraw is needed.
type Hoverer interface {
	Hover(x, y int) bool
}

// hover forwards pointer coordinates to c if it implements Hoverer.
func hover(c Card, x, y int) bool {
	h, ok := c.(Hoverer)
	return ok && h.Hover(x, y)
}

// Wheeler identifies sub-regions where mouse wheel events go to the card instead of the manager's overflow scroller.
type Wheeler interface {
	Wheels(x, y int) bool
}

// wheels reports whether c handles wheel events itself at content cell (x, y).
func wheels(c Card, x, y int) bool {
	w, ok := c.(Wheeler)
	return ok && w.Wheels(x, y)
}

func grabs(c Card, x, y int) bool {
	g, ok := c.(Grabber)
	return ok && g.Grabs(x, y)
}

// Floater is a card that opens as a floating dialog over the tiles.
type Floater interface {
	Floating() bool
}

// Closable allows a card to block closing while Closable returns false.
type Closable interface {
	Closable() bool
}

// Raw routes all key presses directly to the card, firing only actions from the card's own contexts.
type Raw interface {
	Raw() bool
}

func raw(c Card) bool {
	r, ok := c.(Raw)
	return ok && r.Raw()
}

// Holder is a container card that reports whether it contains a given child card.
type Holder interface {
	Holds(Card) bool
}

// Copier copies the card's active selection, returning false when nothing is selected.
type Copier interface {
	CopySelection() (tea.Cmd, bool)
}

// Selector is a card that selects all of its text on the select-all command.
type Selector interface {
	SelectAll()
}

// topper is a card that exposes the topmost card in a view stack.
type topper interface {
	Top() Card
}

// inner unwraps container cards (Tabs or topper) to the currently visible leaf card.
func inner(c Card) Card {
	for range 8 {
		switch v := c.(type) {
		case *Tabs:
			c = v.current()
		case topper:
			if top := v.Top(); top != nil && top != c {
				c = top
				continue
			}
			return c
		default:
			return c
		}
	}
	return c
}

// Painter renders directly into a cleared uv.Buffer sized to the card content area.
type Painter interface {
	Paint(buf *uv.Buffer)
}

// Passer allows a Raw card to pass specific key presses through to external keymap contexts.
type Passer interface {
	Passes(tea.KeyPressMsg) bool
}

func passes(c Card, msg tea.KeyPressMsg) bool {
	p, ok := c.(Passer)
	return ok && p.Passes(msg)
}

// Tracker receives all pointer motion events over its content in content coordinates.
type Tracker interface {
	Tracks() bool
}

func tracks(c Card) bool {
	t, ok := c.(Tracker)
	return ok && t.Tracks()
}

// Addressed is a message routed only to its target card instead of broadcast.
type Addressed interface {
	Addressee() Card
}

// Animator advances internal card animations by dt seconds (0 snaps to rest) and reports whether a redraw is needed.
type Animator interface {
	Animate(dt float64) bool
}

// Waker keeps the frame clock running while idle (for example, interval refreshes).
type Waker interface {
	Awake() bool
}

func wakes(c Card) bool {
	w, ok := c.(Waker)
	return ok && w.Awake()
}

// Positioned receives its content origin in composed screen coordinates before painting (for ToastRegion or pointer alignment).
type Positioned interface {
	Origin(x, y int)
}

// Stateful persists card state across sessions via State and SetState.
type Stateful interface {
	State() any
	SetState(json.RawMessage) error
}

// FocusMsg is sent to a card when it gains or loses input focus.
type FocusMsg struct {
	Focused bool
}

// ClosedMsg is sent to a card when it closes.
type ClosedMsg struct{}

// EndedMsg notifies open cards that the host window is exiting due to quit, signal, lost terminal, or reconnect. Because the card
// remains in the saved layout, handlers should release only external resources like child processes.
type EndedMsg struct{}

// keyOf returns c's stable key, falling back to its title.
func keyOf(c Card) string {
	if k, ok := c.(Keyed); ok {
		return k.Key()
	}
	return c.Title()
}

// glyphOf returns c's custom glyph or the theme default card icon.
func glyphOf(c Card, t theme.Theme) string {
	if g, ok := c.(Glypher); ok {
		return g.Glyph()
	}
	return t.Glyphs.Card
}

// Backer lets an overlay intercept the close action to step back internally before dismissing.
type Backer interface {
	Back() bool
}

func closable(c Card) bool {
	cl, ok := c.(Closable)
	return !ok || cl.Closable()
}

func floats(c Card) bool {
	f, ok := c.(Floater)
	return ok && f.Floating()
}

func minSize(c Card) (int, int) {
	if s, ok := c.(Sized); ok {
		return s.MinSize()
	}
	return 0, 0
}

// Hint defines a bottom-border action button. Keybindings map to enter, esc, y, n, card-specific keys, or digits (unless typing is active).
type Hint struct {
	Action string
	// Label is the button text, defaulting to the action's label when empty.
	Label string
	// Key assigns an explicit shortcut ('y', 'n', or a digit) handled ahead of the keymap.
	Key string
	By  string
}

// Hinter provides bottom-border action buttons for the card.
type Hinter interface {
	Hints() []Hint
}

// Typer reports whether alphanumeric keys currently go into text input rather than triggering buttons.
type Typer interface {
	Typing() bool
}

// TakesText reports whether alphanumeric keys route to text input for c (unwrapping Tabs).
func TakesText(c Card) bool {
	if g, grouped := c.(*Tabs); grouped {
		return TakesText(g.current())
	}
	if raw(c) {
		return true
	}
	if t, ok := c.(Typer); ok {
		return t.Typing()
	}
	for _, ctx := range contextsOf(c) {
		switch ctx {
		case keys.Text, keys.Search, keys.Edit, keys.Capture:
			return true
		}
	}
	return false
}

// Kinded supplies a category name (such as Session or Terminal) for command palette grouping.
type Kinded interface {
	Kind() string
}

// Answerer filters which context actions a card handles so the palette omits unused ones.
type Answerer interface {
	Answers(action string) bool
}

func answers(c Card, action string) bool {
	a, ok := c.(Answerer)
	return !ok || a.Answers(action)
}

func hintsOf(c Card) []Hint {
	if h, ok := c.(Hinter); ok {
		return h.Hints()
	}
	return nil
}

// Footer renders a custom status line in the bottom border within room columns.
type Footer interface {
	Footer(room int) FooterLine
}

// FooterLine defines left and right segments rendered in the bottom border.
type FooterLine struct {
	Left, Right string
	// Spans lists clickable column ranges in Left or Right.
	Spans []FooterSpan
}

// FooterSpan maps relative columns [X0, X1) in Left (or Right when Right is true) to a click Action.
type FooterSpan struct {
	X0, X1 int
	Right  bool
	Action string
}

// Contexter returns active keymap contexts while focused, ordered from most to least specific.
type Contexter interface {
	Contexts() []string
}

func contextsOf(c Card) []string {
	if k, ok := c.(Contexter); ok {
		return k.Contexts()
	}
	return nil
}

// ActionMsg is a keymap action fired at the focused card.
type ActionMsg struct {
	ID string
}
