// Package wm is a tiling window manager for terminal cards with workspaces, floating dialogs, a command palette and spring motion.
package wm

import (
	"encoding/json"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Card is a panel that the manager places, frames and feeds messages.
type Card interface {
	Title() string
	Init() tea.Cmd
	Update(tea.Msg) (Card, tea.Cmd)
	View(width, height int) string
}

// Keyed is a card with a stable identity, so opening it twice focuses the card that is already open.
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

// Titled is a card that offers its title in shorter whole forms too, such as a dialog's trail of views without its first views. The frame
// shows the longest form that fits beside the pieces that outrank the title, and no title when none fits, so a title never shows cut.
type Titled interface {
	// Titles returns the title's forms, longest first. The first form is the card's Title.
	Titles() []string
}

// titleForms returns a card's title forms, longest first: the forms that a Titled card offers, or its title alone. A card without a title
// has an empty list.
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

// Liner is a card with a line on its top edge beside its title: what the card does now, then its facts, most important first.
type Liner interface {
	Line() Line
}

// Line is a card's top edge line: Doing, what the card does now, then Facts, most important first. Doing outranks the title and shows
// whenever it fits the edge with its blanks. The facts show on the edge all together or not at all: they sit there only when Doing, every
// fact and the title's longest form fit the edge whole together, and otherwise the edge shows Doing beside the longest title form that fits
// and no fact. A card that holds its facts (FactsHolder) then shows them in its content, so a fact never leaves the screen for want of
// room on the edge. A click on the facts fires Action, which opens every fact.
type Line struct {
	Doing  string
	Facts  []string
	Action string
}

// FactsHolder is a Liner that shows its line's facts in its content when they do not all fit on its top edge. Before the manager draws the
// card's content w columns wide, it calls FactsInside and passes fit: true when the line's doing text, all the line's facts and the
// title's longest form fit the edge whole together. The card answers whether its facts show in its content now, and whether its content
// changed for that, and the manager then draws the content again in the same frame. The edge shows the facts only while the card keeps
// them out of its content.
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

// SweepScroller is a card with text that scrolls while a sweep is held past its edge, so one sweep can cover more text than one window
// shows.
type SweepScroller interface {
	// SweepArea returns the window rows that the scrolling text fills: the first row and one past the last row
	SweepArea() (top, bottom int)
	// SweepScroll scrolls the text by rows, with negative rows toward its start, and returns the rows it moved
	SweepScroll(rows int) int
	// SweepRows returns the plain text for the window rows between from and to, counted from the first window row, including rows
	// outside the window
	SweepRows(from, to int) []string
}

// Grabber is a card with controls that a press grabs, such as a scrollbar's thumb. Grabs reports whether a press at the content cell grabs
// one. The press then goes to the card, and so does every move until the button comes up anywhere, inside the card or outside it, instead
// of starting a text sweep. A card that holds others passes the question to the card under the cell.
type Grabber interface {
	Grabs(x, y int) bool
}

// Hoverer is a card that lights a control under the pointer, such as a scrollbar's thumb. Hover gets the pointer's content cell on every
// move over the card's content with no button held, and -1, -1 once the pointer leaves the content. It reports whether the card's look
// changed, and the card is drawn again only then, so a pointer moving over nothing that lights draws nothing. A card that holds others
// passes the pointer to the card under it, and -1, -1 to the card it left.
type Hoverer interface {
	Hover(x, y int) bool
}

// hover tells the card where the pointer is and reports whether its look changed.
func hover(c Card, x, y int) bool {
	h, ok := c.(Hoverer)
	return ok && h.Hover(x, y)
}

// Wheeler is a card with panes that scroll on their own, such as a list's rows beside its intro. Wheels reports whether a wheel turn at the
// content cell scrolls one of those panes. While the manager scrolls a card's view because it draws more rows than its content box, the
// turn goes to the card where Wheels reports true, and scrolls the view everywhere else. A card that holds others passes the question to
// the card under the cell.
type Wheeler interface {
	Wheels(x, y int) bool
}

// wheels reports whether a wheel turn at the content cell scrolls one of the card's own panes.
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

// Closable is a card that can refuse the close command: the close command leaves the card open while Closable returns false.
type Closable interface {
	Closable() bool
}

// Raw is a card that takes every key as typed while Raw returns true. Only the actions in the card's own contexts still fire.
type Raw interface {
	Raw() bool
}

func raw(c Card) bool {
	r, ok := c.(Raw)
	return ok && r.Raw()
}

// Holder is a card that wraps other cards and reports whether it wraps a given card.
type Holder interface {
	Holds(Card) bool
}

// Copier is a card that copies the text it has selected.
// It reports false when nothing is selected, and the interrupt key then does its own work.
type Copier interface {
	CopySelection() (tea.Cmd, bool)
}

// Selector is a card that selects all of its text on the select-all command.
type Selector interface {
	SelectAll()
}

// topper is a card that shows one of the views it stacks, such as a dialog.
type topper interface {
	Top() Card
}

// inner returns the card a container shows now: a tab group's current tab, or a dialog's top view.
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

// Painter is a card that paints its content into cells itself. The buffer matches the content size and is cleared beforehand.
type Painter interface {
	Paint(buf *uv.Buffer)
}

// Passer is a raw card that still lets some keys fire actions in other contexts, such as the terminal window keys.
type Passer interface {
	Passes(tea.KeyPressMsg) bool
}

func passes(c Card, msg tea.KeyPressMsg) bool {
	p, ok := c.(Passer)
	return ok && p.Passes(msg)
}

// Tracker is a card that receives every pointer motion over its content, in content coordinates.
type Tracker interface {
	Tracks() bool
}

func tracks(c Card) bool {
	t, ok := c.(Tracker)
	return ok && t.Tracks()
}

// Addressed is a message for only one card. The manager delivers it to that card instead of every card, even after the card closed.
type Addressed interface {
	Addressee() Card
}

// Animator is a card that moves on its own. Animate takes scaled seconds, or zero to jump to rest, and reports whether the view changed.
type Animator interface {
	Animate(dt float64) bool
}

// Waker is a card that needs the frame clock running even while the screen rests, such as a card that refreshes on an interval.
type Waker interface {
	Awake() bool
}

func wakes(c Card) bool {
	w, ok := c.(Waker)
	return ok && w.Awake()
}

// Positioned is a card that receives the screen cell where its content starts before it paints, in the composed frame's columns, which
// the pointer and ToastRegion use too. Pictures placed by screen position do not need it: the kit finds them in each composed frame by their
// cell marks.
type Positioned interface {
	Origin(x, y int)
}

// Stateful is a card that keeps state between runs. On the next start, SetState receives the state that State reported.
type Stateful interface {
	State() any
	SetState(json.RawMessage) error
}

// FocusMsg is sent to a card when it gains or loses the input focus.
type FocusMsg struct {
	Focused bool
}

// ClosedMsg is sent to a card after it closes, before its frame leaves the stage.
type ClosedMsg struct{}

// keyOf returns the identity that finds a card again: its key, otherwise its title.
func keyOf(c Card) string {
	if k, ok := c.(Keyed); ok {
		return k.Key()
	}
	return c.Title()
}

// glyphOf returns the glyph that a card sets for itself, or the theme card mark when the card has no glyph.
func glyphOf(c Card, t theme.Theme) string {
	if g, ok := c.(Glypher); ok {
		return g.Glyph()
	}
	return t.Glyphs.Card
}

// Backer is an overlay with its own step behind the close key. Back takes the key for that step and returns true, or returns false to
// let the overlay close.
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

// Hint is a button on the bottom edge of the focused card. Enter presses the first button, tab moves to the next button, and a click
// presses any button. A button shows the one key that presses it, and that key is enter, esc, y, n or a number: the key among those four
// that the keymap binds to its action, otherwise the next free number, 1 to 9 and then 0. While the card takes text, a number types, so
// the numbered buttons do not show a key and answer only tab and a click. A button never shows a key that does something else at the
// card now (buttonKeys).
type Hint struct {
	Action string
	// Label is the word on the button. When empty, the button shows its action's label
	Label string
	// Key is a key that the card gives the button: y, n or a number. The manager presses the button on that key itself, ahead of the keymap
	Key string
	By  string
}

// Hinter is a card with buttons for the things to do with what it shows now. Enter presses the first button.
type Hinter interface {
	Hints() []Hint
}

// Typer is a card that reports whether letters and numbers typed now go into its text, such as a field with the cursor in it. A card that
// is not a Typer takes text while one of its keymap contexts is a text field context.
type Typer interface {
	Typing() bool
}

// TakesText reports whether letters and numbers typed now go into the card's text, so a number key types there instead of pressing a
// button. A card that takes every key as typed takes text. A tab group answers for its shown tab.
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

// Kinded is a card that reports its kind, such as Session or Terminal, for the commands that the palette lists for the card.
type Kinded interface {
	Kind() string
}

// Answerer is a card that reports which actions in its contexts it uses, so the palette lists only those actions.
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

// Footer is a card that paints its own status line into its bottom edge. Footer receives room, the column count for both parts together.
type Footer interface {
	Footer(room int) FooterLine
}

// FooterLine is the status that a card paints into its bottom edge: a part at the left end and a part at the right end, with the border
// running between them.
type FooterLine struct {
	Left, Right string
	// Spans lists the spans in either part that fire an action when clicked
	Spans []FooterSpan
}

// FooterSpan marks the columns from X0 to X1 in a footer part, counted from the first cell in that part, that fire Action when clicked.
// Right selects the right part.
type FooterSpan struct {
	X0, X1 int
	Right  bool
	Action string
}

// Contexter is a card that lists the active keymap contexts while it has the input focus, most specific first.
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
