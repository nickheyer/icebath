package cards

import (
	"cmp"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// HubContext is the keymap context for shared management row actions.
const HubContext = "hub"

// HubViewContext is the keymap context for dialog-level back and refresh actions.
const HubViewContext = "hub.view"

// HubEmptyContext is the keymap context active when the selected choice can be cleared.
const HubEmptyContext = "hub.emptying"

// RegisterHubKeys registers shared dialog, menu, and form keymap contexts and actions.
func RegisterHubKeys(km *keys.Map) {
	for name, doc := range map[string]string{HubContext: "dialog rows", HubViewContext: "dialogs", MenuAreasContext: "menu areas",
		MenuPageContext: "menu pages", HubEmptyContext: "choices that may be left unset"} {
		if keys.ContextDoc(name) == "" {
			if err := keys.AddContext(name, doc); err != nil {
				panic(err)
			}
		}
	}
	for _, a := range []keys.Action{
		{ID: "hub.use", Context: HubContext, Label: "open", Doc: "Open or use the selected row", Default: []string{"enter"}, Quiet: true},
		// These actions omit default keys because dialogs assign numbered button shortcuts.
		{ID: "hub.add", Context: HubContext, Label: "add", Doc: "Add a new item", Quiet: true},
		{ID: "hub.edit", Context: HubContext, Label: "edit", Doc: "Edit the selected row", Quiet: true},
		{ID: "hub.rename", Context: HubContext, Label: "rename", Doc: "Rename the selected row", Quiet: true},
		{ID: "hub.remove", Context: HubContext, Label: "remove", Doc: "Remove the selected row", Quiet: true},
		{ID: "hub.up", Context: HubContext, Label: "move up", Doc: "Move the selected row up", Default: []string{"shift+up"},
			Quiet: true},
		{ID: "hub.down", Context: HubContext, Label: "move down", Doc: "Move the selected row down",
			Default: []string{"shift+down"}, Quiet: true},
		{ID: "hub.back", Context: HubViewContext, Label: "back", Doc: "Go back, or close the dialog", Default: []string{"esc"}, Quiet: true},
		{ID: "hub.refresh", Context: HubViewContext, Label: "refresh", Doc: "Reload the rows", Default: []string{"ctrl+r"}, Quiet: true},
		// Shares the form empty shortcut so clearing works consistently.
		{ID: "hub.empty", Context: HubEmptyContext, Label: "empty", Doc: "Leave the choice unset", Default: []string{"ctrl+l"}, Quiet: true},
		{ID: "menu.in", Context: MenuAreasContext, Label: "open", Doc: "Focus the settings page", Default: []string{"right"}, Quiet: true},
		{ID: "menu.out", Context: MenuPageContext, Label: "back", Doc: "Focus the section list", Default: []string{"left"}, Quiet: true},
	} {
		km.Register(a)
	}
	registerFormKeys(km)
}

// NoteLevel classifies hub feedback: NoteBusy shows an inline footer spinner, others emit toasts.
type NoteLevel int

const (
	// NoteInfo emits an info toast.
	NoteInfo NoteLevel = iota
	// NoteBusy shows a spinner and status text in the hub footer until cleared.
	NoteBusy
	// NoteDone emits a success toast.
	NoteDone
	// NoteFailed emits an error toast.
	NoteFailed
)

// noteToast returns the toast notification level for an outcome note level.
func noteToast(level NoteLevel) wm.Level {
	switch level {
	case NoteInfo:
		return wm.Info
	case NoteDone:
		return wm.Success
	case NoteFailed:
		return wm.Error
	}
	return 0
}

// Hub manages a stack of cards over a root view with shared navigation and an animated footer.
type Hub struct {
	env   *Env
	key   string
	stack []wm.Card
	// note, busy, and failed track the active footer spinner or inline error text; gen prevents stale Over calls from clearing newer notes.
	note   string
	busy   bool
	failed bool
	gen    int
	// busySince records when the current note began; spun tracks the last spinner frame.
	busySince time.Time
	spun      int
	// screen returns the underlying screen size for dialog sizing.
	screen func() (int, int)
	// onClose callbacks run after the hub leaves the screen.
	onClose []func() tea.Cmd
	shown   bool
	// sticky hubs stay open behind other overlays instead of dismissing on blur.
	sticky bool
	// prompted hubs guard answer keys briefly after opening unprompted and forward external wheel events.
	prompted bool
	w, h     int
	// menu links to the hosting Menu when used as a menu pane; nil for standalone dialogs.
	menu *Menu
	// job tracks whether the next pushed view continues a direct user task.
	job bool
	// next is a one-shot callback invoked when the stack reaches depth.
	next  func() tea.Cmd
	depth int
	// emptying stores the active clear-choice handler, or nil.
	emptying *emptying
	// body, noted, and sight cache the rendered top view, footer note, and visible body row count.
	body  bodyShot
	noted hubNoteShot
	sight int
	// trailNames and trailForms cache generated breadcrumb title variants.
	trailNames []string
	trailForms []string
}

// emptying pairs a view with the callback run when hub.empty clears its choice.
type emptying struct {
	view wm.Card
	then func() tea.Cmd
}

// bodyShot caches the top view lines padded to body height and the visible slice above the footer.
type bodyShot struct {
	ok      bool
	w, rows int
	view    string
	lines   []string
	cut     int
	text    string
}

// hubNoteShot caches wrapped note lines and repaints only the spinner line on frame updates.
type hubNoteShot struct {
	ok           bool
	note         string
	failed       bool
	w, h         int
	look         look
	lead         string
	parts, lines []string
}

// Window manager interfaces delegated by Hub to its top view.
var _ interface {
	wm.Card
	wm.Titled
	wm.Keyed
	wm.Glypher
	wm.Statuser
	wm.Cursorer
	wm.Hinter
	wm.Contexter
	wm.Raw
	wm.Typer
	wm.Selectable
	wm.Sized
	wm.Backer
	wm.Grabber
	wm.Hoverer
	wm.Wheeler
	wm.Answerer
	wm.Animator
	wm.Waker
} = (*Hub)(nil)

// NewHub creates a Hub wrapping root, sized via screen.
func NewHub(env *Env, key string, root wm.Card, screen func() (int, int)) *Hub {
	return &Hub{env: env, key: key, stack: []wm.Card{root}, screen: screen}
}

// Stick marks the hub as sticky so it remains open behind other overlays until answered or dismissed.
func (h *Hub) Stick() { h.sticky = true }

// Sticky reports whether the hub stays open behind other overlays.
func (h *Hub) Sticky() bool { return h.sticky }

// Prompted marks an unprompted hub as sticky, guards its answer keys against accidental presses, and forwards external wheel events.
func (h *Hub) Prompted() { h.sticky, h.prompted = true, true }

// Guarded reports whether answer keys are briefly guarded after appearance or typing.
func (h *Hub) Guarded() bool { return h.prompted }

// PassesWheel reports whether wheel events outside the hub scroll the underlying window.
func (h *Hub) PassesWheel() bool { return h.prompted }

// OnClose registers fn to execute after the hub leaves the screen.
func (h *Hub) OnClose(fn func() tea.Cmd) { h.onClose = append(h.onClose, fn) }

// Top returns the topmost view on the hub stack.
func (h *Hub) Top() wm.Card { return h.stack[len(h.stack)-1] }

// Root returns the bottommost root view on the hub stack.
func (h *Hub) Root() wm.Card { return h.stack[0] }

// Holds reports whether c is on the hub stack or is a step inside a stacked Steps card.
func (h *Hub) Holds(c wm.Card) bool { return h.holder(c) != nil }

// holder returns the stacked card matching or containing c, or nil.
func (h *Hub) holder(c wm.Card) wm.Card {
	for _, view := range h.stack {
		if view == c {
			return view
		}
		if steps, ok := view.(*Steps); ok && slices.Contains(steps.steps, c) {
			return view
		}
	}
	return nil
}

// Depth returns the number of views pushed above the root view.
func (h *Hub) Depth() int { return len(h.stack) - 1 }

// Shown reports whether the hub is currently visible on screen.
func (h *Hub) Shown() bool {
	if h.menu != nil {
		return h.menu.shows(h)
	}
	return h.shown
}

// Empties binds hub.empty to then while view is the active top view; nil clears any prior binding.
func (h *Hub) Empties(view wm.Card, then func() tea.Cmd) {
	h.emptying = nil
	if view != nil && then != nil {
		h.emptying = &emptying{view: view, then: then}
	}
}

// stackMsg requests pushing view onto the hub containing from.
type stackMsg struct{ from, view wm.Card }

func (m stackMsg) Addressee() wm.Card { return m.from }

// leaveMsg requests closing view from its hosting hub.
type leaveMsg struct{ view wm.Card }

func (m leaveMsg) Addressee() wm.Card { return m.view }

// stack returns a command to push view onto the hub containing from.
func stack(from, view wm.Card) tea.Cmd {
	return func() tea.Msg { return stackMsg{from: from, view: view} }
}

// leave returns a command to close view in its hosting hub.
func leave(view wm.Card) tea.Cmd { return func() tea.Msg { return leaveMsg{view: view} } }

// empties reports whether hub.empty applies to the active view.
func (h *Hub) empties() bool {
	e := h.emptying
	return e != nil && h.face() == e.view
}

// emptied executes and clears the active emptying handler.
func (h *Hub) emptied() tea.Cmd {
	e := h.emptying
	h.emptying = nil
	return e.then()
}

// Push adds c onto the stack, blurring the previous top view and focusing c.
func (h *Hub) Push(c wm.Card) tea.Cmd {
	h.clearFailed()
	h.opened()
	// Clear hover highlights on the view being backgrounded.
	hoverOf(h.Top(), -1, -1)
	cmds := []tea.Cmd{h.send(h.Top(), wm.FocusMsg{})}
	h.stack = append(h.stack, c)
	cmds = append(cmds, c.Init(), h.send(c, wm.FocusMsg{Focused: true}))
	if next := h.next; next != nil && len(h.stack) >= h.depth {
		h.next = nil
		cmds = append(cmds, next())
	}
	return tea.Batch(cmds...)
}

// At runs then immediately when stack depth >= depth, or defers it until depth is reached.
func (h *Hub) At(depth int, then func() tea.Cmd) tea.Cmd {
	if len(h.stack) >= depth {
		return then()
	}
	h.next, h.depth = then, depth
	return nil
}

// Picked closes the menu after a single-pick task if the user entered directly and made no other changes.
func (h *Hub) Picked() tea.Cmd {
	if h.menu != nil && h.menu.direct {
		return h.Leave()
	}
	return nil
}

// opened clears direct mode once additional views open, preserving it for the initial job view.
func (h *Hub) opened() {
	switch {
	case h.job:
		h.job = false
	case h.menu != nil:
		h.menu.direct = false
	}
}

// face returns the active card (the active step for Steps, otherwise Top).
func (h *Hub) face() wm.Card {
	if steps, ok := h.Top().(*Steps); ok && len(steps.steps) > 0 {
		return steps.Step()
	}
	return h.Top()
}

// Finish completes the user's task, closing the menu/dialog if direct or closing view otherwise.
func (h *Hub) Finish(view wm.Card) tea.Cmd {
	switch {
	case h.menu != nil && h.menu.direct:
		return h.Leave()
	case h.menu == nil && (view == nil || view == h.Root()):
		return h.Leave()
	case view == nil:
		return nil
	}
	return h.Close(view)
}

// Direct marks the next menu task as a direct single-shot action that auto-closes on completion.
func (h *Hub) Direct() {
	if h.menu != nil {
		h.menu.Direct()
		h.job = true
	}
}

// Leave requests dismissal of the standalone hub or its hosting menu.
func (h *Hub) Leave() tea.Cmd {
	var dialog wm.Card = h
	if h.menu != nil {
		dialog = h.menu
	}
	return wm.RequestDismissOf(dialog)
}

// Closer is implemented by hub views that need cleanup notification when permanently removed.
type Closer interface {
	Closed() tea.Cmd
}

// closed invokes Closer.Closed if c implements it.
func closed(c wm.Card) tea.Cmd {
	if closer, ok := c.(Closer); ok {
		return closer.Closed()
	}
	return nil
}

// Pop closes the top view and restores focus to the underlying view, keeping root.
func (h *Hub) Pop() tea.Cmd {
	if len(h.stack) == 1 {
		return nil
	}
	h.clearFailed()
	top := h.Top()
	h.stack = h.stack[:len(h.stack)-1]
	return tea.Batch(h.send(top, wm.FocusMsg{}), closed(top), h.send(h.Top(), wm.FocusMsg{Focused: true}))
}

// PopTo pops views down to c, doing nothing if c is absent or already on top.
func (h *Hub) PopTo(c wm.Card) tea.Cmd {
	i := slices.Index(h.stack, c)
	if i < 0 || i == len(h.stack)-1 {
		return nil
	}
	var cmds []tea.Cmd
	for len(h.stack) > i+1 {
		cmds = append(cmds, h.Pop())
	}
	return tea.Batch(cmds...)
}

// Swap replaces the top view with c while preserving the rest of the stack.
func (h *Hub) Swap(c wm.Card) tea.Cmd {
	h.clearFailed()
	h.opened()
	top := h.Top()
	h.stack[len(h.stack)-1] = c
	return tea.Batch(h.send(top, wm.FocusMsg{}), closed(top), c.Init(), h.send(c, wm.FocusMsg{Focused: true}))
}

// Close removes c from anywhere on the stack except the root view.
func (h *Hub) Close(c wm.Card) tea.Cmd {
	i := slices.Index(h.stack, c)
	switch {
	case i <= 0:
		return nil
	case i == len(h.stack)-1:
		return h.Pop()
	}
	h.stack = slices.Delete(h.stack, i, i+1)
	return tea.Batch(h.send(c, wm.FocusMsg{}), closed(c))
}

// Say updates the footer spinner for NoteBusy, shows inline errors for NoteFailed, and emits a toast for non-busy levels.
func (h *Hub) Say(text string, level NoteLevel) tea.Cmd {
	if level == NoteBusy {
		h.Busy(text)
		return nil
	}
	h.Quiet()
	if level == NoteFailed && strings.TrimSpace(text) != "" {
		h.note, h.failed = text, true
	}
	return wm.Notify(text, noteToast(level))
}

// Busy starts a footer spinner with text and returns a generation token for Over.
func (h *Hub) Busy(text string) int {
	if !h.busy {
		h.busySince, h.spun = time.Now(), 0
	}
	h.gen++
	h.note, h.busy, h.failed = text, true, false
	return h.gen
}

// Over clears the footer spinner if its generation matches note.
func (h *Hub) Over(note int) {
	if h.gen == note {
		h.Quiet()
	}
}

// Fail clears the footer spinner, shows text inline in the footer, and emits an error toast.
func (h *Hub) Fail(text string) tea.Cmd { return h.Say(text, NoteFailed) }

// Done clears the footer spinner and emits a success toast.
func (h *Hub) Done(text string) tea.Cmd { return h.Say(text, NoteDone) }

// Quiet clears the footer spinner and any inline error note.
func (h *Hub) Quiet() {
	h.gen++
	h.note, h.busy, h.failed = "", false, false
}

// clearFailed dismisses a displayed inline error without disturbing an active spinner.
func (h *Hub) clearFailed() {
	if h.failed {
		h.note, h.failed = "", false
	}
}

// Waiting reports whether a footer spinner is active.
func (h *Hub) Waiting() bool { return h.busy }

// send delivers msg to view c and stores any replacement card returned.
func (h *Hub) send(c wm.Card, msg tea.Msg) tea.Cmd {
	next, cmd := c.Update(msg)
	if i := slices.Index(h.stack, c); i >= 0 && next != nil {
		h.stack[i] = next
	}
	return cmd
}

// Title returns the full breadcrumb title for the active stack.
func (h *Hub) Title() string {
	if forms := h.Titles(); len(forms) > 0 {
		return forms[0]
	}
	return ""
}

// Titles returns breadcrumb title variants from longest to shortest without truncating individual titles.
func (h *Hub) Titles() []string {
	names := h.names(nil)
	if slices.Equal(names, h.trailNames) && h.trailForms != nil {
		return h.trailForms
	}
	h.trailNames, h.trailForms = names, trails(h.env.Theme.Glyphs, names)
	return h.trailForms
}

// names appends non-empty view titles to names, skipping consecutive duplicates.
func (h *Hub) names(names []string) []string {
	for _, view := range h.stack {
		if title := view.Title(); title != "" && (len(names) == 0 || names[len(names)-1] != title) {
			names = append(names, title)
		}
	}
	return names
}

// trails formats progressively shorter breadcrumb strings from names using glyph g.
func trails(g theme.Glyphs, names []string) []string {
	switch len(names) {
	case 0:
		return []string{}
	case 1:
		return []string{names[0]}
	}
	sep := " " + g.Forward + " "
	forms := make([]string, 0, len(names))
	for from := range names {
		forms = append(forms, g.Back+" "+strings.Join(names[from:], sep))
	}
	return forms
}

func (h *Hub) Glyph() string {
	if g, ok := h.Root().(wm.Glypher); ok {
		return g.Glyph()
	}
	return ""
}

func (h *Hub) Key() string { return h.key }

func (h *Hub) Init() tea.Cmd { return h.Root().Init() }

func (h *Hub) Selectable() bool { return true }

// Sweeps returns the text of row y as the view on top tells it in the visible body, and the whole row below that.
func (h *Hub) Sweeps(y int, spans []wm.Span) []wm.Span {
	if h != nil && y < h.sight {
		return sweepsOf(h.Top(), y, spans)
	}
	return append(spans, allText)
}

// hubWidth and hubHeight are default dialog dimensions on large screens.
const hubWidth, hubHeight = 104, 30

// dialogMarginX and dialogMarginY are minimum screen margins before a dialog expands to full size.
const dialogMarginX, dialogMarginY = 12, 3

// dialogChromeY is the vertical frame overhead (border plus top/bottom inset).
const dialogChromeY = 2 * (1 + space.InsetY)

// dialogChromeX returns the horizontal frame overhead on a cols-wide terminal.
func dialogChromeX(cols int) int { return 2 * (1 + space.InsetXAt(cols)) }

// dialogScreenW and dialogScreenH are fallback screen dimensions before Screen is known.
const dialogScreenW, dialogScreenH = 120, 40

// dialogSize clamps dialog dimensions (w, h) to centered size or full screen when margins are tight.
func dialogSize(screen func() (int, int), w, h int) (int, int) {
	sw, sh := dialogScreenW, dialogScreenH
	if screen != nil {
		sw, sh = screen()
	}
	if sw-w-dialogChromeX(sw) < 2*dialogMarginX {
		w = sw
	}
	if sh-h-dialogChromeY < 2*dialogMarginY {
		h = sh
	}
	return w, h
}

// DialogSize computes centered or full-screen dialog dimensions using default hub dimensions for zero values.
func DialogSize(screen func() (int, int), w, h int) (int, int) {
	return dialogSize(screen, cmp.Or(w, hubWidth), cmp.Or(h, hubHeight))
}

// Fitted is implemented by hub views that report their row height at width w.
type Fitted interface {
	Rows(w int) int
}

// hubLeast is the minimum opening height of a hub dialog.
const hubLeast = 7

// MinSize computes the hub's opening size from its views and reserved footer height.
func (h *Hub) MinSize() (int, int) {
	w, _ := dialogSize(h.screen, hubWidth, 0)
	ht := hubLeast
	for _, view := range h.stack {
		hostView(view)
		rows := hubHeight
		if f, ok := view.(Fitted); ok {
			rows = f.Rows(cmp.Or(h.w, w))
		}
		ht = max(ht, min(rows, hubHeight))
	}
	return dialogSize(h.screen, w, ht+footRows)
}

// Raw reports whether the top view expects all raw keystrokes.
func (h *Hub) Raw() bool {
	r, ok := h.Top().(wm.Raw)
	return ok && r.Raw()
}

// Typing reports whether keystrokes go to the top view's text input.
func (h *Hub) Typing() bool { return wm.TakesText(h.Top()) }

// Contexts returns active keymap contexts, adding HubViewContext and HubEmptyContext when applicable.
func (h *Hub) Contexts() []string {
	var out []string
	if c, ok := h.Top().(wm.Contexter); ok {
		out = c.Contexts()
	}
	// Form handles Escape directly and accepts arbitrary text, so omit hub contexts.
	_, form := h.face().(*Form)
	list, listed := h.face().(*List)
	filtering := listed && list.Picks() && slices.Contains(out, keys.Search)
	if !form && (filtering || !takesTyping(out)) {
		out = append(slices.Clone(out), HubViewContext)
	}
	if h.empties() {
		out = append(slices.Clone(out), HubEmptyContext)
	}
	return out
}

// Answers reports whether the top view or hub.empty consumes action.
func (h *Hub) Answers(action string) bool {
	if action == "hub.empty" {
		return h.empties()
	}
	a, ok := h.Top().(wm.Answerer)
	return !ok || a.Answers(action)
}

// takesTyping reports whether any context in ctxs accepts typed text.
func takesTyping(ctxs []string) bool {
	for _, c := range ctxs {
		switch c {
		case keys.Edit, keys.Search, keys.Confirm, keys.Capture, keys.Text, FormTextContext:
			return true
		}
	}
	return false
}

// Hints returns the top view's action hints with the back/close/cancel hint appended.
func (h *Hub) Hints() []wm.Hint {
	var hints []wm.Hint
	if c, ok := h.Top().(wm.Hinter); ok {
		hints = c.Hints()
	}
	out, label := "hub.back", lang.T("back")
	// Multi-step flows go back to the prior step instead of closing the dialog.
	steps, stepped := h.Top().(*Steps)
	later := stepped && steps.Len() > 1
	if len(h.stack) == 1 && (h.menu == nil || h.menu.areas == h) && !later {
		label = lang.T("close")
	}
	switch top := h.face().(type) {
	case *Form:
		out, label = "form.cancel", lang.T("cancel")
		if later {
			label = lang.T("back")
		}
	case *Page:
		if top.ask != nil {
			return hints
		}
	case *List:
		if top.capture != nil || top.ask != nil || top.edit != nil {
			return hints
		}
		// Escape clears an active filter before closing.
		if top.pick || top.bar.Active() {
			out = "search.close"
			if top.Query() != "" || !top.pick {
				label = lang.T("clear search")
			}
		}
	}
	// Choice lists show an explicit button to clear the selection.
	if _, listed := h.face().(*List); listed && h.empties() {
		hints = append(slices.Clone(hints), wm.Hint{Action: "hub.empty"})
	}
	if slices.ContainsFunc(hints, func(hint wm.Hint) bool { return hint.Action == out }) {
		return hints
	}
	return append(slices.Clone(hints), wm.Hint{Action: out, Label: label})
}

func (h *Hub) Status() string {
	if s, ok := h.Top().(wm.Statuser); ok {
		return s.Status()
	}
	return ""
}

// Cursor returns the top view's cursor if within the visible body area above the footer.
func (h *Hub) Cursor() *tea.Cursor {
	if c, ok := h.Top().(wm.Cursorer); ok {
		if at := c.Cursor(); at != nil && at.Y < h.sight {
			return at
		}
	}
	return nil
}

// Grabs reports whether pressing (x, y) grabs a scrollbar within the visible body area.
func (h *Hub) Grabs(x, y int) bool {
	g, ok := h.Top().(wm.Grabber)
	return ok && y < h.sight && g.Grabs(x, y)
}

// Hover updates scrollbar hover state within the visible body area.
func (h *Hub) Hover(x, y int) bool {
	if y >= h.sight {
		x, y = -1, -1
	}
	return hoverOf(h.Top(), x, y)
}

// Wheels reports whether wheel scrolling at (x, y) scrolls a pane within the visible body area.
func (h *Hub) Wheels(x, y int) bool { return y < h.sight && wheelsOf(h.Top(), x, y) }

// Tracks reports whether the top view tracks all pointer motion.
func (h *Hub) Tracks() bool { return tracksAll(h.Top()) }

// tracksAll reports whether card c tracks pointer motion.
func tracksAll(c wm.Card) bool {
	t, ok := c.(wm.Tracker)
	return ok && t.Tracks()
}

// hoverOf sends pointer coordinates to card c and reports whether its appearance changed.
func hoverOf(c wm.Card, x, y int) bool {
	hv, ok := c.(wm.Hoverer)
	return ok && hv.Hover(x, y)
}

// wheelsOf reports whether wheel scrolling at (x, y) scrolls a pane in card c.
func wheelsOf(c wm.Card, x, y int) bool {
	w, ok := c.(wm.Wheeler)
	return ok && w.Wheels(x, y)
}

// spin returns the current footer spinner frame index.
func (h *Hub) spin() int { return SpinFrame(h.busySince) }

// Animate advances the top view and footer spinner animations.
func (h *Hub) Animate(dt float64) bool {
	moved := false
	if h.Waiting() && !h.prompting() {
		if frame := h.spin(); frame != h.spun {
			h.spun, moved = frame, true
		}
	}
	a, ok := h.Top().(wm.Animator)
	return (ok && a.Animate(dt)) || moved
}

// Awake reports whether the top view or footer spinner is animating.
func (h *Hub) Awake() bool {
	w, ok := h.Top().(wm.Waker)
	return h.Waiting() || (ok && w.Awake())
}

// Back handles Escape by stepping back in Steps, popping the stack, or letting the root close.
func (h *Hub) Back() bool {
	if steps, ok := h.Top().(*Steps); ok {
		if cmd, stepped := steps.back(); stepped {
			h.env.run(cmd)
			return true
		}
	}
	if len(h.stack) == 1 {
		return false
	}
	h.env.run(h.Pop())
	return true
}

// back steps back through the top view, clears an active filter, or closes the view.
func (h *Hub) back() tea.Cmd {
	if b, ok := h.Top().(wm.Backer); ok && b.Back() {
		return nil
	}
	if l, ok := h.face().(*List); ok && l.bar.Shown() && !l.pick {
		before := l.Query()
		l.unfilter()
		return l.searchedSince(before)
	}
	return h.away()
}

// away pops a step, pops the stack, returns focus to menu areas, or dismisses the dialog.
func (h *Hub) away() tea.Cmd {
	if steps, ok := h.Top().(*Steps); ok {
		if cmd, stepped := steps.back(); stepped {
			return cmd
		}
	}
	switch {
	case len(h.stack) > 1:
		return h.Pop()
	case h.menu != nil:
		return h.menu.home(h)
	}
	return wm.RequestDismissOf(h)
}

func (h *Hub) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	if h.failed {
		switch msg.(type) {
		case tea.KeyPressMsg, wm.ActionMsg, tea.MouseClickMsg:
			h.clearFailed()
		}
	}
	switch msg := msg.(type) {
	case stackMsg:
		if h.holder(msg.from) != nil {
			return h, h.Push(msg.view)
		}
		return h, nil
	case leaveMsg:
		if h.holder(msg.view) != nil {
			Stir()
			return h, h.Close(msg.view)
		}
		return h, nil
	case wm.Addressed:
		// Forward addressed messages to the matching stacked view.
		if view := h.holder(msg.Addressee()); view != nil {
			return h, h.send(view, msg)
		}
		return h, nil
	case wm.FocusMsg:
		Stir()
		h.shown = msg.Focused
		return h, h.send(h.Top(), msg)
	case wm.ClosedMsg:
		// Window manager closed this hub; notify stacked views and onClose callbacks.
		Stir()
		h.shown = false
		var cmds []tea.Cmd
		for _, view := range h.stack {
			cmds = append(cmds, closed(view))
		}
		for _, fn := range h.onClose {
			cmds = append(cmds, fn())
		}
		return h, tea.Batch(cmds...)
	case wm.ActionMsg:
		// Hub navigation actions may mutate shared card state.
		switch msg.ID {
		case "hub.empty":
			if h.empties() {
				Stir()
				return h, h.emptied()
			}
		case "hub.back":
			Stir()
			return h, h.back()
		case "form.cancel":
			if f, ok := h.face().(*Form); ok && f.spec.Cancel == nil {
				Stir()
				return h, h.back()
			}
		case "search.close":
			// Escape on a pick list clears typed filter text before navigating back.
			if l, ok := h.face().(*List); ok && l.pick {
				Stir()
				if before := l.Query(); before != "" {
					l.unfilter()
					return h, l.searchedSince(before)
				}
				return h, h.away()
			}
		}
	case tea.MouseMsg:
		// Ignore clicks and wheel events on rows covered by the footer; active drags continue.
		switch msg.(type) {
		case tea.MouseClickMsg, tea.MouseWheelMsg:
			if msg.Mouse().Y >= h.sight {
				return h, nil
			}
		}
	}
	return h, h.send(h.Top(), msg)
}

// prompting reports whether the active view displays an inline prompt in the hub footer.
func (h *Hub) prompting() bool {
	g, ok := h.face().(guest)
	return ok && g.prompting()
}

// guest is implemented by views that delegate their footer area to a hosting Hub.
type guest interface {
	host()
	prompting() bool
	prompted(w int) []string
}

// Views supporting hub footer delegation.
var _ = []guest{(*lister)(nil), (*Page)(nil)}

// hostView marks c (and any nested steps) as hosted by a Hub.
func hostView(c wm.Card) {
	if g, ok := c.(guest); ok {
		g.host()
	}
	if steps, ok := c.(*Steps); ok {
		for _, step := range steps.steps {
			hostView(step)
		}
	}
}

// footLines returns footer lines from the active view's prompt or the hub's busy note.
func (h *Hub) footLines(w int) []string {
	if g, hosts := h.face().(guest); hosts {
		if said := g.prompted(w); said != nil {
			return said
		}
	}
	return h.noteLines(w)
}

// View renders the top view above the reserved footer, overlaying tall footers and updating spinner frames cleanly.
func (h *Hub) View(w, ht int) string {
	h.w, h.h = w, ht
	if narrow(w) {
		// Clear visible sight on narrow panes so pointer and cursor events target nothing.
		h.sight, h.body.ok = 0, false
		return blank(ht)
	}
	// Mark the face view as hosted before rendering so it delegates its footer to the hub.
	hostView(h.face())
	foot := footOf(h.footLines(w), ht, footRows)
	body := footBody(ht, footRows)
	view := h.Top().View(w, body)
	b := &h.body
	if !b.ok || b.w != w || b.rows != body || b.view != view {
		lines := strings.Split(view, "\n")
		for len(lines) < body {
			lines = append(lines, "")
		}
		*b = bodyShot{ok: true, w: w, rows: body, view: view, lines: lines, cut: -1}
	}
	h.sight = footSight(ht, len(foot))
	// Allow overflowing body content to extend above the footer for outer scrolling.
	if len(b.lines) > body {
		h.sight = len(b.lines)
	}
	if b.cut != h.sight {
		b.cut, b.text = h.sight, strings.Join(b.lines[:min(h.sight, len(b.lines))], "\n")
	}
	switch {
	case len(foot) == 0:
		return b.text
	case h.sight == 0:
		return strings.Join(foot, "\n")
	}
	return b.text + "\n" + strings.Join(foot, "\n")
}

// noteLines formats the active busy note or inline error note in the mark column, caching wrapped lines.
func (h *Hub) noteLines(w int) []string {
	if !h.busy && (!h.failed || h.note == "") {
		return nil
	}
	t := h.env.Theme
	if h.failed {
		bad := func(s string) string { return render.Bad(s, t) }
		lead := leadPad
		if mark := t.Glyphs.Fail; mark != "" {
			lead = markLead(mark, bad)
		}
		look := lookOf(t)
		n := &h.noted
		if !n.ok || !n.failed || n.note != h.note || n.w != w || n.h != h.h || n.look != look {
			parts := wrapWords(h.note, max(textWidth(w), 1))
			lines := make([]string, len(parts))
			for i, part := range parts {
				start := leadPad
				if i == 0 {
					start = lead
				}
				lines[i] = render.Fit(start+bad(part), lineWidth(w))
			}
			*n = hubNoteShot{ok: true, note: h.note, failed: true, w: w, h: h.h, look: look, lead: lead, parts: parts, lines: lines}
		}
		return n.lines
	}
	cool := func(s string) string { return render.Cool(s, t) }
	lead, indent := leadPad, ""
	// Omit wide spinners when text column width would fall below textLeast.
	wide := spinnerWidth(t)
	roomy := textWidth(w)-(wide+space.Lead-space.Mark) >= textLeast
	if wide > space.Mark && roomy {
		indent = strings.Repeat(" ", wide+space.Lead-space.Mark)
	}
	switch spinner := render.Spinner(h.spin(), t); {
	case spinner == "", wide > space.Mark && !roomy:
	case indent == "":
		lead = markLead(spinner, cool)
	default:
		lead = leadPad + cool(padRight(spinner, len(indent)))
	}
	look := lookOf(t)
	n := &h.noted
	if !n.ok || n.failed || n.note != h.note || n.w != w || n.h != h.h || n.look != look {
		parts := wrapWords(h.note, max(textWidth(w)-len(indent), 1))
		lines := make([]string, len(parts))
		for i, part := range parts {
			start := leadPad + indent
			if i == 0 {
				start = lead
			}
			lines[i] = render.Fit(start+render.Warm(part, t), lineWidth(w))
		}
		*n = hubNoteShot{ok: true, note: h.note, w: w, h: h.h, look: look, lead: lead, parts: parts, lines: lines}
		return lines
	}
	if lead != n.lead && len(n.lines) > 0 {
		n.lines[0], n.lead = render.Fit(lead+render.Warm(n.parts[0], t), lineWidth(w)), lead
	}
	return n.lines
}

// spinnerWidth returns the maximum display width of the theme's spinner frames.
func spinnerWidth(t theme.Theme) int {
	n := 0
	for _, frame := range t.Glyphs.Spinner {
		n = max(n, ansi.StringWidth(frame))
	}
	return n
}

// padRight pads s with trailing spaces to at least n cells.
func padRight(s string, n int) string {
	if w := ansi.StringWidth(s); w < n {
		return s + strings.Repeat(" ", n-w)
	}
	return s
}
