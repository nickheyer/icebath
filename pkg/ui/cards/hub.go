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

// HubContext is the keymap context for the row keys that every management screen answers the same way.
const HubContext = "hub"

// HubViewContext is the keymap context for the keys that a hub answers on every view without typing: stepping back and reading again.
const HubViewContext = "hub.view"

// HubEmptyContext is the keymap context while the selected choice may be left unset.
const HubEmptyContext = "hub.emptying"

// RegisterHubKeys registers the keys that every management screen shares with the app's keymap.
func RegisterHubKeys(km *keys.Map) {
	for name, doc := range map[string]string{HubContext: "dialog rows", HubViewContext: "dialogs", MenuAreasContext: "menu areas",
		MenuPageContext: "a menu's page", HubEmptyContext: "choices that may be left unset"} {
		if keys.ContextDocs[name] == "" {
			if err := keys.AddContext(name, doc); err != nil {
				panic(err)
			}
		}
	}
	for _, a := range []keys.Action{
		{ID: "hub.use", Context: HubContext, Label: "open", Doc: "Open or use the selected row", Default: []string{"enter"}, Quiet: true},
		// These actions have no default keys, because a dialog gives their buttons number keys.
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
		// The same key as the form's empty key, which clears what was typed
		{ID: "hub.empty", Context: HubEmptyContext, Label: "empty", Doc: "Leave the choice unset", Default: []string{"ctrl+l"}, Quiet: true},
		{ID: "menu.in", Context: MenuAreasContext, Label: "open", Doc: "Focus the settings page", Default: []string{"right"}, Quiet: true},
		{ID: "menu.out", Context: MenuPageContext, Label: "back", Doc: "Focus the section list", Default: []string{"left"}, Quiet: true},
	} {
		km.Register(a)
	}
	registerFormKeys(km)
}

// NoteLevel is the kind of note that a screen gives its hub: work in flight, which the hub shows in its foot, or an action's outcome,
// which the hub raises as a toast.
type NoteLevel int

const (
	// NoteInfo is a report, raised as an information toast.
	NoteInfo NoteLevel = iota
	// NoteBusy is work in flight, shown beside a spinner in the hub's foot until the work ends or an outcome arrives.
	NoteBusy
	// NoteDone is work that finished, raised as a success toast.
	NoteDone
	// NoteFailed is work that failed, raised as an error toast.
	NoteFailed
)

// noteToasts maps each outcome's note level to the level of the toast that the hub raises for it.
var noteToasts = map[NoteLevel]wm.Level{NoteInfo: wm.Info, NoteDone: wm.Success, NoteFailed: wm.Error}

// Hub is a management screen: views stacked over one root list with the same keys on each, and a foot along the bottom for work in flight
// and questions.
type Hub struct {
	env   *Env
	key   string
	stack []wm.Card
	// note is the text beside the spinner while busy reports work in flight, and gen counts the notes so far, so Over clears only its own
	note string
	busy bool
	gen  int
	// busySince is the start time of the note's work in flight, and spun is the spinner's last drawn frame
	busySince time.Time
	spun      int
	// screen returns the screen size under the hub, so it opens wide enough to read
	screen func() (int, int)
	// onClose runs after the hub left the screen
	onClose []func() tea.Cmd
	shown   bool
	// sticky hubs stay beneath a palette or another overlay instead of closing, for a question that waits for its answer
	sticky bool
	// prompted hubs opened on their own instead of by a key, such as a password prompt for some work. Their answer keys wait a moment, and
	// the wheel turned beside them goes to the window under them
	prompted bool
	w, h     int
	// menu is the hub's menu, as an area's page or as the areas' hub. A standalone dialog has a nil menu
	menu *Menu
	// job reports whether the next pushed view is the user's direct job
	job bool
	// next runs once, when the hub has depth views
	next  func() tea.Cmd
	depth int
	// emptying is the choice the empty key leaves unset, or nil.
	emptying *emptying
	// body has the top view's last drawing with its rows cut or padded to the body, and noted has the last wrapped note. sight is the
	// number of body rows that the foot left in sight at the last drawing, because a foot taller than its kept rows covers the body's last
	// rows, and the pointer reaches only the rows in sight.
	body  bodyShot
	noted hubNoteShot
	sight int
	// trailNames has the views' names behind the last title forms, and trailForms has those forms
	trailNames []string
	trailForms []string
}

// emptying is a choice that may be left unset while its view is on top.
type emptying struct {
	view wm.Card
	then func() tea.Cmd
}

// bodyShot is the top view's last drawing, for its width and row count, with its rows cut or padded to that count. text has the first cut
// rows joined, the rows that the foot left in sight.
type bodyShot struct {
	ok      bool
	w, rows int
	view    string
	lines   []string
	cut     int
	text    string
}

// hubNoteShot is the note as last wrapped and painted, for the width, the hub's height and the theme. The line beside the spinner is painted
// again for each spinner frame, and the others are kept.
type hubNoteShot struct {
	ok           bool
	note         string
	w, h         int
	look         look
	lead         string
	parts, lines []string
}

// Window manager interfaces that the hub answers through its top view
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

// NewHub builds a hub over its root view, sized from the screen under it.
func NewHub(env *Env, key string, root wm.Card, screen func() (int, int)) *Hub {
	return &Hub{env: env, key: key, stack: []wm.Card{root}, screen: screen}
}

// Stick keeps the hub as a question: another overlay keeps it beneath instead of closing it, and only an answer or esc closes it.
func (h *Hub) Stick() { h.sticky = true }

// Sticky reports whether the hub waits beneath other overlays.
func (h *Hub) Sticky() bool { return h.sticky }

// Prompted keeps the hub as a prompt that opened on its own, not by a user's key. It is a question like Stick makes, and its answer keys
// also wait a moment after it appears and while typing continues, so keys meant for the window under it never answer it. The wheel turned
// beside it scrolls the window under the pointer.
func (h *Hub) Prompted() { h.sticky, h.prompted = true, true }

// Guarded reports whether the hub's answer keys wait a moment, like a prompt that opened on its own.
func (h *Hub) Guarded() bool { return h.prompted }

// PassesWheel reports whether the wheel turned beside the hub scrolls the window under the pointer, like beside a prompt that opened on its
// own.
func (h *Hub) PassesWheel() bool { return h.prompted }

// OnClose runs fn after the hub leaves the screen, after the functions added before it.
func (h *Hub) OnClose(fn func() tea.Cmd) { h.onClose = append(h.onClose, fn) }

// Top returns the top view, which takes the keys.
func (h *Hub) Top() wm.Card { return h.stack[len(h.stack)-1] }

// Root returns the hub's root view.
func (h *Hub) Root() wm.Card { return h.stack[0] }

// Holds reports whether the view is stacked on the hub, or is a step in a stacked view.
func (h *Hub) Holds(c wm.Card) bool { return h.holder(c) != nil }

// holder returns the stacked view that is c or contains c, and nil when no view does.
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

// Depth returns the number of views stacked over the root.
func (h *Hub) Depth() int { return len(h.stack) - 1 }

// Shown reports whether the hub is on screen: a standalone dialog while the window manager shows it, and an area's page while its menu
// shows and the page is visible.
func (h *Hub) Shown() bool {
	if h.menu != nil {
		return h.menu.shows(h)
	}
	return h.shown
}

// Empties has the empty key run then while view, made already, is on top of the hub. Then closes the view.
// A nil view or then forgets the choice before.
func (h *Hub) Empties(view wm.Card, then func() tea.Cmd) {
	h.emptying = nil
	if view != nil && then != nil {
		h.emptying = &emptying{view: view, then: then}
	}
}

// stackMsg asks the hub with from among its views to put view on top.
type stackMsg struct{ from, view wm.Card }

func (m stackMsg) Addressee() wm.Card { return m.from }

// leaveMsg asks the hub with view among its views to close it.
type leaveMsg struct{ view wm.Card }

func (m leaveMsg) Addressee() wm.Card { return m.view }

// stack puts view on top of the hub with from among its views.
// A cards view uses it, since it has no hub to push onto.
func stack(from, view wm.Card) tea.Cmd {
	return func() tea.Msg { return stackMsg{from: from, view: view} }
}

// leave closes view in the hub it is in.
func leave(view wm.Card) tea.Cmd { return func() tea.Msg { return leaveMsg{view: view} } }

// empties reports whether the empty key leaves a choice unset now: its view is the one on top.
func (h *Hub) empties() bool {
	e := h.emptying
	return e != nil && h.face() == e.view
}

// emptied leaves the choice unset.
func (h *Hub) emptied() tea.Cmd {
	e := h.emptying
	h.emptying = nil
	return e.then()
}

// Push puts a view on top, and the view under it waits until it closes.
func (h *Hub) Push(c wm.Card) tea.Cmd {
	h.opened()
	// The view under the new one puts out the light under the pointer, so it comes back unlit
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

// At runs then once the hub has depth views, counting its first, and immediately when it already has them. A screen uses it to put a
// control over the page it pushes, with the pages above it in the area, once it read their content.
func (h *Hub) At(depth int, then func() tea.Cmd) tea.Cmd {
	if len(h.stack) >= depth {
		return then()
	}
	h.next, h.depth = then, depth
	return nil
}

// Picked ends a one-pick job after the picked value is saved: the menu closes when the user came straight in for the job and did nothing
// else there since. Nothing else closes, because the picker already closed its own list.
func (h *Hub) Picked() tea.Cmd {
	if h.menu != nil && h.menu.direct {
		return h.Leave()
	}
	return nil
}

// opened records that another view opened in the hub's menu, so the user's direct job is no longer their only action there. The job's own
// view, when it is the first pushed since Direct, keeps the job direct.
func (h *Hub) opened() {
	switch {
	case h.job:
		h.job = false
	case h.menu != nil:
		h.menu.direct = false
	}
}

// face returns the top view where the user works: a job's visible step for a job in steps, otherwise the top view itself.
func (h *Hub) face() wm.Card {
	if steps, ok := h.Top().(*Steps); ok && len(steps.steps) > 0 {
		return steps.Step()
	}
	return h.Top()
}

// Finish ends the user's job. The menu closes when the user came straight into it for this job and did nothing else there since. In every
// other case the hub closes the view, unless the view is nil. A standalone dialog closes itself when the view is nil or is its first view.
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

// Direct says that the user came straight to one job on the hub, like a command for one job: the next pushed view's job, which may come
// after a read, or the top view's job when nothing is pushed. In a menu, Finish then closes the menu unless the user does something else
// there first. A standalone dialog is unchanged.
func (h *Hub) Direct() {
	if h.menu != nil {
		h.menu.Direct()
		h.job = true
	}
}

// Leave closes the hub's dialog: the hub itself when it is standalone, otherwise its menu.
func (h *Hub) Leave() tea.Cmd {
	var dialog wm.Card = h
	if h.menu != nil {
		dialog = h.menu
	}
	return wm.RequestDismissOf(dialog)
}

// Closer is a hub view that is notified when it leaves the hub permanently, through its way back, through the code that closes it, or with
// the hub itself, so it stops its work.
type Closer interface {
	Closed() tea.Cmd
}

// closed notifies a view that leaves the hub, when the view asks for it.
func closed(c wm.Card) tea.Cmd {
	if closer, ok := c.(Closer); ok {
		return closer.Closed()
	}
	return nil
}

// Pop closes the top view and gives the keys back to the view under it. The root stays.
func (h *Hub) Pop() tea.Cmd {
	if len(h.stack) == 1 {
		return nil
	}
	top := h.Top()
	h.stack = h.stack[:len(h.stack)-1]
	return tea.Batch(h.send(top, wm.FocusMsg{}), closed(top), h.send(h.Top(), wm.FocusMsg{Focused: true}))
}

// PopTo closes every view down to c, which stays on top. It closes nothing when c is not stacked.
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

// Swap replaces the top view with c, such as another root tab, and the views keep their order.
func (h *Hub) Swap(c wm.Card) tea.Cmd {
	h.opened()
	top := h.Top()
	h.stack[len(h.stack)-1] = c
	return tea.Batch(h.send(top, wm.FocusMsg{}), closed(top), c.Init(), h.send(c, wm.FocusMsg{Focused: true}))
}

// Close closes c wherever it is stacked. The root stays.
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

// Say gives the hub a note. Work in flight shows beside a spinner in the hub's foot while it lasts. An outcome returns its toast, drawn
// nowhere in the hub, and ends the work in flight.
func (h *Hub) Say(text string, level NoteLevel) tea.Cmd {
	if level == NoteBusy {
		h.Busy(text)
		return nil
	}
	h.Quiet()
	return wm.Notify(text, noteToasts[level])
}

// Busy shows work in flight beside a spinner in the hub's foot and returns the note's number, which the work's starter later passes to
// Over. The text may be empty, which shows the spinner alone.
func (h *Hub) Busy(text string) int {
	if !h.busy {
		h.busySince, h.spun = time.Now(), 0
	}
	h.gen++
	h.note, h.busy = text, true
	return h.gen
}

// Over says that a note's work ended. The note clears when it still has that number, and a later note stays unchanged, such as a note for
// other work started in the meantime.
func (h *Hub) Over(note int) {
	if h.gen == note {
		h.Quiet()
	}
}

// Fail returns a failure reason's error toast and ends the work in flight.
func (h *Hub) Fail(text string) tea.Cmd { return h.Say(text, NoteFailed) }

// Done returns finished work's success toast and ends the work in flight.
func (h *Hub) Done(text string) tea.Cmd { return h.Say(text, NoteDone) }

// Quiet clears the work in flight from the hub's foot.
func (h *Hub) Quiet() {
	h.gen++
	h.note, h.busy = "", false
}

// Waiting reports whether the hub's work is still in flight.
func (h *Hub) Waiting() bool { return h.busy }

// send passes a message to a hub view and keeps the card it returns in the view's place.
func (h *Hub) send(c wm.Card, msg tea.Msg) tea.Cmd {
	next, cmd := c.Update(msg)
	if i := slices.Index(h.stack, c); i >= 0 && next != nil {
		h.stack[i] = next
	}
	return cmd
}

// Title returns the first view's title. From a view opened over it, it returns the back mark and the full trail to that view, each view
// named once.
func (h *Hub) Title() string {
	if forms := h.Titles(); len(forms) > 0 {
		return forms[0]
	}
	return ""
}

// Titles returns the hub's title forms, longest first (wm.Titled): the full trail, then the trail through its last views, one view fewer
// each time down to the top view's name alone. Every form shows its views' names whole, so the frame shows the longest form that fits and
// never a cut trail. The forms are made again only after the views' names changed.
func (h *Hub) Titles() []string {
	names := h.names(nil)
	if slices.Equal(names, h.trailNames) && h.trailForms != nil {
		return h.trailForms
	}
	h.trailNames, h.trailForms = names, trails(h.env.Theme.Glyphs, names)
	return h.trailForms
}

// names returns the given names followed by every stacked view's name, each named once.
func (h *Hub) names(names []string) []string {
	for _, view := range h.stack {
		if title := view.Title(); title != "" && (len(names) == 0 || names[len(names)-1] != title) {
			names = append(names, title)
		}
	}
	return names
}

// trails returns a trail's forms, longest first: the first name alone for a trail with one name, otherwise the back mark and the names
// from the first view to the top view, then the same without the first names, down to the back mark and the top view's name.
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

// hubWidth and hubHeight are a hub's columns and rows on a screen with room to spare around it.
const hubWidth, hubHeight = 104, 30

// dialogMarginX and dialogMarginY are the columns and rows that the screen must show on each side of a dialog's frame for the dialog to
// float. With less, the dialog covers the screen on that axis, because a thin strip beneath it only adds noise.
const dialogMarginX, dialogMarginY = 12, 3

// dialogChromeY is the number of rows that a dialog's frame adds around its content: the border and the inset above and below.
const dialogChromeY = 2 * (1 + space.InsetY)

// dialogChromeX returns the number of columns that a dialog's frame adds around its content on a terminal cols columns wide: the border
// and the inset on each side, the same inset the window manager keeps there.
func dialogChromeX(cols int) int { return 2 * (1 + space.InsetXAt(cols)) }

// dialogScreenW and dialogScreenH are the screen columns and rows that a dialog assumes before the app has a screen.
const dialogScreenW, dialogScreenH = 120, 40

// dialogSize returns the content size for a dialog of w by h: w by h, centered on a screen with room around the frame, and the full screen
// on an axis without that room. Hubs and menus both open at this size.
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

// DialogSize returns the opening content size for another dialog, such as an extension's modal widget, by the hub and menu rule: w by h
// centered on a screen with room around its frame, and the full screen on an axis without that room. A zero w or h takes the hub size.
func DialogSize(screen func() (int, int), w, h int) (int, int) {
	return dialogSize(screen, cmp.Or(w, hubWidth), cmp.Or(h, hubHeight))
}

// Fitted is a hub view that knows its row count at a width, so the hub opens only as tall as its content.
type Fitted interface {
	Rows(w int) int
}

// hubLeast is a hub's smallest opening height, with room for an empty view's text.
const hubLeast = 7

// MinSize opens the hub at a readable width, centered on a large screen and covering a small one. Its height fits its tallest view plus the
// rows it keeps along its bottom for its foot.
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

// Raw reports whether the top view asks for every key as typed.
func (h *Hub) Raw() bool {
	r, ok := h.Top().(wm.Raw)
	return ok && r.Raw()
}

// Typing reports whether letters and numbers typed now go into the top view's text (wm.Typer), so a number types there instead of pressing
// a numbered button.
func (h *Hub) Typing() bool { return wm.TakesText(h.Top()) }

// Contexts returns the top view's keymap contexts. Going back and reloading are added while the view ignores typing, or while its typing
// only filters a pick list. A key capture, a question or an open cell keeps those keys out.
func (h *Hub) Contexts() []string {
	var out []string
	if c, ok := h.Top().(wm.Contexter); ok {
		out = c.Contexts()
	}
	// A form answers esc itself and may take any letter, so the hub's own keys stay out of it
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

// Answers reports whether the top view uses the action, so a key that it leaves unused goes to the next action bound to that key.
func (h *Hub) Answers(action string) bool {
	if action == "hub.empty" {
		return h.empties()
	}
	a, ok := h.Top().(wm.Answerer)
	return !ok || a.Answers(action)
}

// takesTyping reports whether a view with these contexts takes typed text, so letter keys must reach it.
func takesTyping(ctxs []string) bool {
	for _, c := range ctxs {
		switch c {
		case keys.Edit, keys.Search, keys.Confirm, keys.Capture, keys.Text, FormTextContext:
			return true
		}
	}
	return false
}

// Hints returns the top view's buttons with the way out last: cancel on a form, back from a view opened over another and from every job
// step after the first, close from the first view, and back from an area page's first view too, which gives the keys back to the areas. A
// view that asks a question or captures a key shows its own way out.
func (h *Hub) Hints() []wm.Hint {
	var hints []wm.Hint
	if c, ok := h.Top().(wm.Hinter); ok {
		hints = c.Hints()
	}
	out, label := "hub.back", lang.T("back")
	// A job in steps goes back a step from every step after its first, so only its first step closes the dialog or cancels the job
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
		// Esc in a filter clears what was typed before it leaves
		if top.pick || top.bar.Active() {
			out = "search.close"
			if top.Query() != "" || !top.pick {
				label = lang.T("clear search")
			}
		}
	}
	// A choice list has no empty row, so it shows a button that empties it.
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

// Cursor returns the top view's cursor while it sits in the body rows in sight, and none while the foot covers it.
func (h *Hub) Cursor() *tea.Cursor {
	if c, ok := h.Top().(wm.Cursorer); ok {
		if at := c.Cursor(); at != nil && at.Y < h.sight {
			return at
		}
	}
	return nil
}

// Grabs reports whether a press at the cell grabs a scrollbar in the top view. The rows that the foot covers grab nothing.
func (h *Hub) Grabs(x, y int) bool {
	g, ok := h.Top().(wm.Grabber)
	return ok && y < h.sight && g.Grabs(x, y)
}

// Hover passes the pointer to the top view, which lights a scrollbar under it, and reports whether the view's look changed. The rows that
// the foot covers light nothing.
func (h *Hub) Hover(x, y int) bool {
	if y >= h.sight {
		x, y = -1, -1
	}
	return hoverOf(h.Top(), x, y)
}

// Wheels reports whether a wheel turn at the cell scrolls one of the top view's panes.
func (h *Hub) Wheels(x, y int) bool { return y < h.sight && wheelsOf(h.Top(), x, y) }

// Tracks reports whether the top view follows every pointer move, such as a terminal that reports the mouse to its program.
func (h *Hub) Tracks() bool { return tracksAll(h.Top()) }

// tracksAll reports whether a view follows every pointer move.
func tracksAll(c wm.Card) bool {
	t, ok := c.(wm.Tracker)
	return ok && t.Tracks()
}

// hoverOf tells a view where the pointer is, -1, -1 once it left the view, and reports whether the view's look changed.
func hoverOf(c wm.Card, x, y int) bool {
	hv, ok := c.(wm.Hoverer)
	return ok && hv.Hover(x, y)
}

// wheelsOf reports whether a wheel turn at the cell scrolls one of the view's own panes.
func wheelsOf(c wm.Card, x, y int) bool {
	w, ok := c.(wm.Wheeler)
	return ok && w.Wheels(x, y)
}

// spin returns the current spinner frame beside work in flight.
func (h *Hub) spin() int { return SpinFrame(h.busySince) }

// Animate steps the top view's motion and the spinner beside work in flight, and draws again only when either changed. The spinner counts
// only while the foot shows it, because a question or a key capture prompt takes the foot's place over the note.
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

// Awake keeps the frames coming while the top view moves or work is in flight.
func (h *Hub) Awake() bool {
	w, ok := h.Top().(wm.Waker)
	return h.Waiting() || (ok && w.Awake())
}

// Back handles esc while the hub's view takes typing and has no own step back: a job in steps goes back a step, a stacked view closes, and
// the root lets the hub close.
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

// back takes one step back: the top view steps back first, then a filter clears, then the top view goes away.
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

// away removes the top view: a job in steps goes back a step, a stacked view closes, an area page's first view gives the keys back to the
// areas, and any other hub's first view closes the dialog.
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
		// A message for a view goes to that view, wherever it is stacked
		if view := h.holder(msg.Addressee()); view != nil {
			return h, h.send(view, msg)
		}
		return h, nil
	case wm.FocusMsg:
		// The window manager closes a hub overlay when it loses the focus, so losing the focus means leaving the screen. The hub notifies its
		// views and owners, which may change other cards' content
		Stir()
		h.shown = msg.Focused
		cmds := []tea.Cmd{h.send(h.Top(), msg)}
		if !msg.Focused {
			for _, view := range h.stack {
				cmds = append(cmds, closed(view))
			}
			for _, fn := range h.onClose {
				cmds = append(cmds, fn())
			}
		}
		return h, tea.Batch(cmds...)
	case wm.ActionMsg:
		// The hub's own step back closes views or clears a filter, which may change other cards' content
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
			// Esc on a pick list first clears the typed text, then goes back, and closes the hub from its first view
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
		// The foot's rows, and the body rows that a tall foot covers, ignore presses and the wheel. A drag that a view took hold of follows
		// the pointer there too, and ends wherever the button comes up
		switch msg.(type) {
		case tea.MouseClickMsg, tea.MouseWheelMsg:
			if msg.Mouse().Y >= h.sight {
				return h, nil
			}
		}
	}
	return h, h.send(h.Top(), msg)
}

// prompting reports whether the face view shows a question or a key capture prompt in the hub's foot.
func (h *Hub) prompting() bool {
	g, ok := h.face().(guest)
	return ok && g.prompting()
}

// guest is a view that leaves the rows along its bottom to its hub. The hub shows the view's question or key capture prompt instead of the
// hub's note.
type guest interface {
	host()
	prompting() bool
	prompted(w int) []string
}

// Every kit view that keeps its own foot leaves the foot to its hub.
var _ = []guest{(*lister)(nil), (*Page)(nil)}

// hostView marks the view, and each step in a job of steps, as on the hub when the view leaves its bottom rows to the hub.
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

// footLines returns the text that the hub shows in its foot: the face's question or key capture prompt first, then the work in flight. It
// returns nothing while there is neither.
func (h *Hub) footLines(w int) []string {
	if g, hosts := h.face().(guest); hosts {
		if said := g.prompted(w); said != nil {
			return said
		}
	}
	return h.noteLines(w)
}

// View returns the top view over the foot. The foot keeps a gap and one row of text (footRows), and the top view is laid out above them.
// Text that is there for a moment, a question, a key capture prompt or a busy note, shows in the kept rows, and when it needs more it
// covers the top view's last rows without moving any row above them. A top view that draws more rows than it is given, or a foot taller
// than the hub, makes the hub taller than its rows, and the window around it scrolls them, so nothing is cut. A frame that only moves the
// note's spinner draws the spinner's line again and keeps the top view's last drawing, padded once.
func (h *Hub) View(w, ht int) string {
	h.w, h.h = w, ht
	if narrow(w) {
		// A pane too narrow for text shows neither the top view nor the foot, and sets the rows in sight to zero, so the pointer and the
		// cursor reach nothing
		h.sight, h.body.ok = 0, false
		return blank(ht)
	}
	// The face learns that it is on the hub first, so it leaves its foot to the hub. The top view is laid out above the rows kept for the
	// foot, and a question, a key capture prompt or a busy note that needs more rows covers the view's last rows without laying the view out
	// again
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
	// A view that draws more rows than the body shows every row above the foot, and the hub comes out taller than its rows, which the window
	// around it scrolls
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

// noteLines returns the work in flight beside its spinner, wrapped so it reads in full and set at the text column, and nothing while no
// work is in flight. The spinner turns in the mark column, so the text starts at the text column. A spinner wider than the mark column,
// such as the moon's phases, turns at the text column instead, with a blank after it, and every line of the note starts after that blank.
// The note is wrapped and painted once, and the spinner's line is painted again for each frame.
func (h *Hub) noteLines(w int) []string {
	if !h.busy {
		return nil
	}
	t := h.env.Theme
	cool := func(s string) string { return render.Cool(s, t) }
	lead, indent := leadPad, ""
	// A wide spinner shows only while the text keeps its narrowest column beside it, and the note goes without it otherwise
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
	if !n.ok || n.note != h.note || n.w != w || n.h != h.h || n.look != look {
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

// spinnerWidth returns the width of the theme's widest spinner frame.
func spinnerWidth(t theme.Theme) int {
	n := 0
	for _, frame := range t.Glyphs.Spinner {
		n = max(n, ansi.StringWidth(frame))
	}
	return n
}

// padRight returns s padded with spaces to n cells.
func padRight(s string, n int) string {
	if w := ansi.StringWidth(s); w < n {
		return s + strings.Repeat(" ", n-w)
	}
	return s
}
