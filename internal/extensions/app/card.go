package app

import (
	"bytes"
	"cmp"
	"context"
	"image/color"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"google.golang.org/protobuf/proto"

	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	extensionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wheel"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// widgetCard is one shown widget: its place, the state from the last extension answer, the last rendered lines and the drawings made
// from them
type widgetCard struct {
	shelf     *widgets
	extension string
	spec      *protocolv1.Widget
	key       string
	// registered is the widget key from extension registration, and every widget call sends that key
	registered string
	// overlay reports whether the widget opened over the windows rather than around the transcript
	overlay bool
	// ready reports whether the open call returned the first state. Until then the widget is not rendered and does not receive keys
	ready bool
	state []byte
	view  *protocolv1.WidgetView
	// drawn reports whether the first lines arrived, and failed is the reason the last call failed, shown in place of the widget
	drawn  bool
	failed string
	// askC and askR are the size from the last render request, sent counts the sent renders, and landed is the newest render that arrived,
	// so an older answer never replaces a newer answer
	askC, askR   int
	sent, landed uint64
	// ticking reports whether the widget refreshes on its interval, halt ends the active refresh run, changing reports whether a call that
	// changes the widget state is active, and pending has the keys pressed during that call, to pass on after it
	ticking  bool
	halt     context.CancelFunc
	changing bool
	pending  []*protocolv1.Key
	closed   bool
	// opened is the time the widget opened, which drives the spinner until the first lines arrive, and spun is the last drawn spinner frame
	opened time.Time
	spun   int
	// version counts the changes to the widget content, and lines, box and text cache the drawn lines, the drawn box and the drawn view
	version          uint64
	lines, box, text drawing
	// scroll scrolls a modal widget's lines beside its scrollbar while they run past its window, and boxScroll an ambient widget's lines
	// beside the scrollbar inside its box
	scroll, boxScroll toolsapp.Scroller
	turns, boxTurns   *wheel.Wheel
}

// drawing caches the lines drawn for a widget, with the size, the look and the content version that produced them
type drawing struct {
	set        bool
	cols, rows int
	look       theme.ID
	version    uint64
	lines      []string
	// inset is the number of columns between the box border and its lines. top is the first visible line, and lit is the scrollbar part lit
	// under the pointer when the box was drawn.
	inset int
	top   int
	lit   render.ScrollPart
}

// of reports whether the drawing matches the size, the look and the version
func (d drawing) of(cols, rows int, look theme.ID, version uint64) bool {
	return d.set && d.cols == cols && d.rows == rows && d.look == look && d.version == version
}

func (c *widgetCard) Title() string { return "/" + c.spec.GetId() }
func (c *widgetCard) Key() string   { return c.key }
func (c *widgetCard) Glyph() string { return c.shelf.kit.Env.Theme.Glyphs.Ext }
func (c *widgetCard) Init() tea.Cmd { return nil }
func (c *widgetCard) Raw() bool     { return true }

// A modal widget closes by its own answer, its close keys or its close button, and waits beneath an overlay that comes up over it
func (c *widgetCard) Sticky() bool { return true }

// Status returns the widget help text and the key that closes the widget
func (c *widgetCard) Status() string {
	t := c.shelf.kit.Env.Theme
	closer := "palette.close"
	if c.takes() {
		closer = "interrupt"
	}
	hint := ""
	if key := c.shelf.kit.Env.Keys.Display(closer); key != "" {
		hint = key + " closes"
	}
	if help := printable(c.spec.GetHelp()); help != "" && hint != "" {
		return help + " " + t.Glyphs.Sep + " " + hint
	}
	return cmp.Or(printable(c.spec.GetHelp()), hint)
}

// MinSize opens a modal widget's window like a hub: its own width or the hub width, centered on a large screen and covering a small one.
func (c *widgetCard) MinSize() (int, int) {
	return cards.DialogSize(c.shelf.kit.WM.Size, max(int(c.spec.GetWidth()), 0), 0)
}

// Whether the widget takes the keys pressed over it: it says it does and its last call did not fail
func (c *widgetCard) takes() bool { return c.spec.GetInput() && c.failed == "" }

// loading reports whether the widget is opening or waiting for its first lines, while a spinner shows in its place
func (c *widgetCard) loading() bool { return !c.drawn && c.failed == "" && !c.closed }

// waiting reports whether a modal widget is loading, and the window manager turns its spinner
func (c *widgetCard) waiting() bool { return c.overlay && c.loading() }

// Animate draws the spinner again each time it turns while the first lines are on their way
func (c *widgetCard) Animate(float64) bool { return c.waiting() && c.turned() }

// Awake keeps the frames coming while the spinner turns
func (c *widgetCard) Awake() bool { return c.waiting() }

// turned reports whether the spinner moved to another frame since it was last drawn, and records the new frame
func (c *widgetCard) turned() bool {
	frame := cards.SpinFrame(c.opened)
	if frame == c.spun {
		return false
	}
	c.spun = frame
	return true
}

// spinner returns the line with a spinner and the word loading that shows while the widget loads
func (c *widgetCard) spinner(t theme.Theme) string { return cards.Spinning(cards.Loading, c.opened, t) }

// place returns the ambient widget position around the transcript
func (c *widgetCard) place() string { return cmp.Or(places[c.spec.GetZone()], toolsapp.TopRight) }

// every returns the widget refresh interval. Zero means the widget never refreshes
func (c *widgetCard) every() time.Duration { return c.spec.GetRefresh().AsDuration() }

// redraw marks a change in the widget content, so the widget is drawn again, around the transcript too for an ambient widget
func (c *widgetCard) redraw() {
	c.version++
	if !c.overlay {
		c.shelf.changed()
	}
}

// fail keeps the reason that the widget's last call failed and drops the keys pressed in the meantime. The widget keeps showing what
// it drew last, and a toast says why the call failed, once for each new reason.
func (c *widgetCard) fail(reason string) tea.Cmd {
	line := strs.Line(reason)
	again := line == c.failed
	c.failed, c.pending = line, nil
	c.redraw()
	if again {
		return nil
	}
	return wm.Notify(c.Title()+": "+line, wm.Error)
}

// fit asks the extension to render the widget at a new size, once for each size. While the widget opens, fit only records the size for
// the first render
func (c *widgetCard) fit(cols, rows int) {
	if c.closed || cols <= 0 || rows <= 0 || cols == c.askC && rows == c.askR {
		return
	}
	c.askC, c.askR = cols, rows
	if c.ready {
		go c.shelf.kit.Apply(c.render)
	}
}

// Asks the extension for the widget's lines at the size last asked for, an answer older than one that landed left out. The refreshing
// starts again from the lines that landed, at the size they were asked at
func (c *widgetCard) render() tea.Cmd {
	if c.closed || !c.ready || c.askC <= 0 || c.askR <= 0 {
		return nil
	}
	c.sent++
	sent := c.sent
	request := &extensionsv1.RenderWidgetRequest{Extension: c.extension, Id: c.registered, State: c.state, Cols: int32(c.askC), Rows: int32(c.askR)}
	ctx, service := c.shelf.kit.Env.Ctx, c.shelf.service
	return tui.Async(func() func() tea.Cmd {
		response, err := service.RenderWidget(ctx, request)
		return func() tea.Cmd {
			if c.closed || sent <= c.landed {
				return nil
			}
			c.landed = sent
			defer c.rearm()
			if err != nil {
				return c.fail(lang.Reason(err))
			}
			view := response.GetView()
			if c.drawn && c.failed == "" && proto.Equal(view, c.view) {
				return nil
			}
			c.view, c.failed, c.drawn = view, "", true
			c.redraw()
			return nil
		}
	})
}

// outset is the starting point for a refresh run: the refreshed widget, its state and the lines drawn from that state at the size, the
// failure reason that the widget shows, and the refresh settings
type outset struct {
	service    extensionsv1connect.ExtensionServiceClient
	kit        *tui.Kit
	extension  string
	id         string
	state      []byte
	view       *protocolv1.WidgetView
	cols, rows int
	failed     string
	tick       bool
	every      time.Duration
}

// answer is the result of one refresh: the state from the tick and whether the widget stays open, the lines rendered from that state at the
// size, and the tick or render error
type answer struct {
	state          []byte
	open           bool
	view           *protocolv1.WidgetView
	rendered       bool
	ticked, failed error
}

// start ends the active refresh run and starts refreshing the widget on its interval from its current state
func (c *widgetCard) start() {
	c.pause()
	if c.every() <= 0 || c.closed || !c.ready {
		c.ticking = false
		return
	}
	c.ticking = true
	ctx, halt := context.WithCancel(c.shelf.kit.Env.Ctx)
	c.halt = halt
	go refreshes(ctx, c, outset{service: c.shelf.service, kit: c.shelf.kit, extension: c.extension, id: c.registered, state: c.state, view: c.view,
		cols: c.askC, rows: c.askR, failed: c.failed, tick: c.spec.GetTick(), every: max(c.every(), shortest)})
}

// begin starts refreshing the widget. While a call that changes the widget state is active, that call starts the refreshing when it lands
func (c *widgetCard) begin() {
	if c.changing {
		c.ticking = c.every() > 0
		return
	}
	c.start()
}

// pause ends the active refresh run. The widget refreshes again once a new run starts
func (c *widgetCard) pause() {
	if c.halt != nil {
		c.halt()
		c.halt = nil
	}
}

// rearm restarts the refresh run from the current widget state when the widget is refreshing and no call that changes its state is active
func (c *widgetCard) rearm() {
	if c.ticking && !c.changing {
		c.start()
	}
}

// refreshes updates a widget on its interval, off the UI loop, until the run ends: first a tick when the widget ticks, then its lines at the
// current size. A refresh that did not change the widget's state or view, or that failed with the error already shown, waits for the next
// interval. Any other refresh goes to the UI loop, which ends the run and starts the next run from the widget's new state
func refreshes(ctx context.Context, c *widgetCard, from outset) {
	timer := time.NewTimer(from.every)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		got := answer{state: from.state, open: true}
		if from.tick {
			response, err := from.service.TickWidget(ctx, &extensionsv1.TickWidgetRequest{Extension: from.extension, Id: from.id, State: from.state})
			got.ticked, got.state, got.open = err, response.GetState().GetState(), response.GetState().GetOpen()
		}
		if got.ticked == nil && got.open && from.cols > 0 && from.rows > 0 {
			response, err := from.service.RenderWidget(ctx, &extensionsv1.RenderWidgetRequest{Extension: from.extension, Id: from.id,
				State: got.state, Cols: int32(from.cols), Rows: int32(from.rows)})
			got.view, got.rendered, got.failed = response.GetView(), err == nil, err
		}
		switch {
		case ctx.Err() != nil:
			return
		case !got.news(from):
			timer.Reset(from.every)
			continue
		}
		from.kit.Apply(func() tea.Cmd { return c.refreshed(ctx, from, got) })
		return
	}
}

// news reports whether a refresh changed the widget state or view since the run started, or failed with an error other than the error the
// widget shows
func (got answer) news(from outset) bool {
	switch {
	case got.ticked != nil || !got.open || !bytes.Equal(got.state, from.state):
		return true
	case got.failed != nil:
		return strs.Line(lang.Reason(got.failed)) != from.failed
	case !got.rendered:
		return false
	}
	return from.failed != "" || !proto.Equal(got.view, from.view)
}

// refreshed takes a refresh's result, unless its run ended in the meantime: the state it answered, then the lines it rendered while the
// widget's size is still their requested size, otherwise the lines requested again at the current size. A failed tick raises a toast
// and stops the refreshing until the widgets are read again. Any other refresh starts the next run from the widget's current state.
func (c *widgetCard) refreshed(ctx context.Context, from outset, got answer) tea.Cmd {
	switch {
	case ctx.Err() != nil || c.closed:
		return nil
	case got.ticked != nil:
		c.pause()
		c.ticking = false
		return c.fail(lang.Reason(got.ticked))
	case !got.open:
		return c.close()
	}
	moved := !bytes.Equal(got.state, c.state)
	c.state = got.state
	var cmd tea.Cmd
	switch {
	case got.failed != nil:
		cmd = c.fail(lang.Reason(got.failed))
	case got.rendered && from.cols == c.askC && from.rows == c.askR:
		// Newer than every render that was sent before it, which leaves them out when they land after it
		c.sent++
		c.landed = c.sent
		c.view, c.failed, c.drawn = got.view, "", true
		c.redraw()
	case moved:
		cmd = c.render()
	}
	c.start()
	return cmd
}

// change runs a call that returns the next widget state, one call at a time, and pauses the refreshing during the call. It keeps the
// returned state and renders the lines again, or closes the widget when the returned state is closed. Then it passes on the next pending
// key and restarts the refreshing
func (c *widgetCard) change(call func(ctx context.Context, state []byte) (*protocolv1.WidgetState, error)) tea.Cmd {
	c.changing = true
	c.pause()
	ctx, state := c.shelf.kit.Env.Ctx, c.state
	return tui.Async(func() func() tea.Cmd {
		next, err := call(ctx, state)
		return func() tea.Cmd {
			c.changing = false
			switch {
			case c.closed:
				return nil
			case err != nil:
				cmd := c.fail(lang.Reason(err))
				c.rearm()
				return cmd
			case !next.GetOpen():
				return c.close()
			}
			c.state = next.GetState()
			cmd := tea.Batch(c.render(), c.pressed())
			c.rearm()
			return cmd
		}
	})
}

// press queues a key for the widget and sends the queued keys in press order once no other call changes the widget state
func (c *widgetCard) press(key *protocolv1.Key) tea.Cmd {
	c.pending = append(c.pending, key)
	return c.pressed()
}

// pressed sends the next pending key to the widget once it is ready and no other call changes its state
func (c *widgetCard) pressed() tea.Cmd {
	if c.changing || c.closed || !c.ready || len(c.pending) == 0 {
		return nil
	}
	key := c.pending[0]
	c.pending = c.pending[1:]
	service, extension, id := c.shelf.service, c.extension, c.registered
	return c.change(func(ctx context.Context, state []byte) (*protocolv1.WidgetState, error) {
		response, err := service.PressWidget(ctx, &extensionsv1.PressWidgetRequest{Extension: extension, Id: id, State: state, Key: key})
		return response.GetState(), err
	})
}

// close takes the widget off the screen and ends its refreshing
func (c *widgetCard) close() tea.Cmd {
	if c.closed {
		return nil
	}
	c.forget()
	if !c.overlay {
		c.shelf.kit.WM.Repaint()
		return nil
	}
	return c.shelf.kit.WM.DismissCard(c)
}

// forget releases the widget: its refreshing ends and the shelf drops it
func (c *widgetCard) forget() {
	c.closed, c.ticking, c.pending = true, false, nil
	c.pause()
	w := c.shelf
	if c.overlay {
		if w.modal[c.key] == c {
			delete(w.modal, c.key)
		}
		return
	}
	w.ambient = slices.DeleteFunc(w.ambient, func(other *widgetCard) bool { return other == c })
	w.changed()
}

// gone runs when the widget loses the input. After the window manager finishes the focus change, gone releases a widget that is no longer
// shown
func (c *widgetCard) gone() tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		return func() tea.Cmd {
			if !c.closed && !c.shelf.kit.WM.ShowsOverlay(c) {
				c.forget()
			}
			return nil
		}
	})
}

func (c *widgetCard) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.MouseWheelMsg:
		dir := 0
		switch msg.Button {
		case tea.MouseWheelUp:
			dir = -1
		case tea.MouseWheelDown:
			dir = 1
		}
		if dir != 0 {
			if c.turns == nil {
				c.turns = wheel.New()
			}
			if step := c.turns.Step(dir, msg.Mod&(tea.ModCtrl|tea.ModShift|tea.ModAlt) != 0, time.Now()); step != 0 {
				c.scroll.Scroll(step)
			}
		}
	case tea.MouseClickMsg:
		if msg.Button == tea.MouseLeft {
			c.scroll.Press(msg.X, msg.Y)
		}
	case tea.MouseMotionMsg:
		c.scroll.Drag(msg.Y, msg.Button != tea.MouseNone)
	case tea.MouseReleaseMsg:
		c.scroll.Release()
	case wm.ClosedMsg:
		c.forget()
	case wm.FocusMsg:
		if !msg.Focused && !c.closed {
			return c, c.gone()
		}
	case tea.KeyPressMsg:
		return c, c.pressKey(msg)
	case tea.PasteMsg:
		if c.takes() && msg.Content != "" {
			return c, c.press(&protocolv1.Key{Text: msg.Content})
		}
	}
	return c, nil
}

// pressKey handles a key pressed over the widget. The interrupt key always closes it. For a widget without input, the close keys close it
// and the moving keys scroll its lines. A widget with input gets every other key.
func (c *widgetCard) pressKey(press tea.KeyPressMsg) tea.Cmd {
	bound := c.shelf.kit.Env.Keys.Lookup([]string{keys.Palette, keys.Panel}, press)
	closes := slices.Contains(bound, "palette.close") || slices.Contains(bound, "panel.close")
	switch {
	case slices.Contains(bound, "interrupt"), !c.takes() && closes:
		return c.close()
	case !c.takes():
		for _, id := range bound {
			switch id {
			case "palette.up":
				c.scroll.Scroll(-1)
			case "palette.down":
				c.scroll.Scroll(1)
			case "palette.page.up":
				c.scroll.Scroll(-c.scroll.Page())
			case "palette.page.down":
				c.scroll.Scroll(c.scroll.Page())
			}
		}
		return nil
	}
	return c.press(keyOf(press))
}

// Grabs reports whether a press on the cell grabs the thumb on the scrollbar beside the widget's lines, so the drag moves the thumb.
func (c *widgetCard) Grabs(x, y int) bool { return c.scroll.Grabs(x, y) }

// Hover lights the part of the scrollbar beside the widget's lines under the pointer, and reports whether that changed.
func (c *widgetCard) Hover(x, y int) bool { return c.scroll.Hover(x, y) }

// Key as widgets read it: the text it typed, and its name such as esc, enter or up without its modifiers
func keyOf(press tea.KeyPressMsg) *protocolv1.Key {
	key := press.Key()
	bare := key
	bare.Mod = 0
	return &protocolv1.Key{Text: key.Text, Name: bare.Keystroke(), Ctrl: key.Mod.Contains(tea.ModCtrl), Alt: key.Mod.Contains(tea.ModAlt),
		Shift: key.Mod.Contains(tea.ModShift)}
}

// View sets the widget's lines at space.Lead and ends them space.Rail columns before the right edge, like the text in every other pane,
// and the extension lays them out in the columns between. Lines that run past the window scroll beside the scrollbar in the rail. A window
// too narrow for a column there gives the lines its full width, and they scroll by the wheel and the keys alone.
func (c *widgetCard) View(width, height int) string {
	t := c.shelf.kit.Env.Theme
	cols, at := width-space.Lead-space.Rail, lead
	railed := width >= render.ScrollbarWidth && cols >= 1
	if !railed {
		cols, at = max(width, 1), ""
	}
	c.fit(cols, height)
	if c.waiting() {
		c.scroll.Hide()
		return cards.LoadingView(width, height, c.opened, t)
	}
	if !c.text.of(width, height, t.ID(), c.seen()) {
		lines := slices.Clone(c.linesAt(cols, height, t))
		for i, line := range lines {
			lines[i] = at + line
		}
		c.text = drawing{set: true, cols: width, rows: height, look: t.ID(), version: c.seen(), lines: lines}
	}
	if !railed {
		return strings.Join(c.scroll.Bare(c.text.lines, 0, 0, width, height), "\n")
	}
	km := c.shelf.kit.Env.Keys
	return strings.Join(c.scroll.Lay(c.text.lines, 0, 0, width, height, km.First("palette.page.up"), km.First("palette.page.down"), nil, t), "\n")
}

// lead is the run of blanks that sets a widget's lines at space.Lead.
var lead = strings.Repeat(" ", space.Lead)

// flat turns line breaks and tabs in span text into spaces so the span stays on its line
var flat = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ")

// linesAt returns every line of the widget at the width, each span styled for its role and each picture drawn by the kit in the rows it
// needs, at most rows rows, starting at its line. Lines past rows scroll into view beside the widget's scrollbar. After a failed call the
// widget shows its last lines, because a toast says why the call failed. The lines are kept until the widget's content, the size or the
// look changes, or a picture it draws is ready.
func (c *widgetCard) linesAt(cols, rows int, t theme.Theme) []string {
	g := c.shelf.kit.Env.Graphics
	if c.lines.of(cols, rows, t.ID(), c.seen()) {
		return c.lines.lines
	}
	var out []string
	for _, line := range c.view.GetLines() {
		if picture := line.GetPicture(); len(picture) > 0 {
			if g != nil && !t.Plain {
				drawn, _ := g.Picture(picture).Rows(cols, rows, t.Surface)
				out = append(out, drawn...)
			}
			continue
		}
		var b strings.Builder
		for _, span := range line.GetSpans() {
			b.WriteString(c.shelf.spanStyles.of(span, t).Render(flat.Replace(ansi.Strip(span.GetText()))))
		}
		out = append(out, strings.Split(render.Wrap(b.String(), cols), "\n")...)
	}
	c.lines = drawing{set: true, cols: cols, rows: rows, look: t.ID(), version: c.seen(), lines: out}
	return out
}

// seen returns a count that changes whenever the widget content changes or a picture that the kit lays out for the widget becomes ready
func (c *widgetCard) seen() uint64 { return c.version + c.shelf.kit.Env.Graphics.Laid() }

// boxAt returns an ambient widget's framed box, at most cols columns wide and rows rows tall, with its command in the top edge and a spinner
// in it while it loads. Its lines sit the current frame inset from each side and space.InsetY rows from the top and bottom edges, and end
// space.Rail columns short of the right inset, where the box's scrollbar shows while the lines run past the box. It returns nil when the
// widget shows nothing, or when the box with its inset and one line does not fit, so the box is left out whole rather than drawn without its
// inset.
func (c *widgetCard) boxAt(cols, rows int, t theme.Theme) []string {
	width := int(c.spec.GetWidth())
	if width <= 0 {
		width = ambientWidth
	}
	width = min(width, cols-2)
	mx, my := c.shelf.kit.Env.InsetX(), space.InsetY
	inner, across := rows-2-2*my, width-2-2*mx
	if width < narrowest || inner < 1 || across < 1 {
		c.boxScroll.Hide()
		return nil
	}
	text, railed := across-space.Rail, across >= render.ScrollbarWidth
	if !railed || text < 1 {
		text, railed = across, false
	}
	c.fit(text, inner)
	if b := c.box; b.of(width, inner, t.ID(), c.seen()) && b.inset == mx && b.top == c.boxScroll.Top() && b.lit == c.boxScroll.Bar().Lit() {
		return b.lines
	}
	lines := []string{c.spinner(t)}
	if !c.loading() {
		lines = c.linesAt(text, inner, t)
	}
	var out []string
	if len(lines) > 0 {
		shown := min(len(lines), inner)
		var laid []string
		if railed {
			laid = c.boxScroll.Lay(lines, 1+mx, 1+my, across, shown, "", "", nil, t)
		} else {
			laid = c.boxScroll.Bare(lines, 1+mx, 1+my, across, shown)
		}
		height := shown + 2 + 2*my
		buf := uv.NewBuffer(width, height)
		paint := cards.NewPainter(buf, t)
		paint.Panel(0, 0, width, height, c.Title(), 1)
		paint.Lines(1+mx, 1+my, across, shown, laid)
		out = make([]string, height)
		for y := range out {
			out[y] = buf.Line(y).Render()
		}
	} else {
		c.boxScroll.Hide()
	}
	c.box = drawing{set: true, cols: width, rows: inner, look: t.ID(), version: c.seen(), lines: out, inset: mx, top: c.boxScroll.Top(),
		lit: c.boxScroll.Bar().Lit()}
	return out
}

// boxPointer handles a mouse message at a cell in an ambient widget's box, counted from the box's first cell. A wheel turn scrolls the box's
// lines by a row, a press on a cap pages, a press on the track grabs the thumb, and a drag moves the grabbed thumb until the button comes up.
// It reports whether the box changed, and only then has it drawn again.
func (c *widgetCard) boxPointer(x, y int, msg tea.MouseMsg) bool {
	top, lit := c.boxScroll.Top(), c.boxScroll.Bar().Lit()
	switch msg := msg.(type) {
	case tea.MouseWheelMsg:
		dir := 0
		switch msg.Button {
		case tea.MouseWheelUp:
			dir = -1
		case tea.MouseWheelDown:
			dir = 1
		}
		if dir != 0 {
			if c.boxTurns == nil {
				c.boxTurns = wheel.New()
			}
			if step := c.boxTurns.Step(dir, msg.Mod&(tea.ModCtrl|tea.ModShift|tea.ModAlt) != 0, time.Now()); step != 0 {
				c.boxScroll.Scroll(step)
			}
		}
	case tea.MouseClickMsg:
		if msg.Button == tea.MouseLeft {
			c.boxScroll.Press(x, y)
		}
	case tea.MouseMotionMsg:
		c.boxScroll.Drag(y, msg.Button != tea.MouseNone)
	case tea.MouseReleaseMsg:
		c.boxScroll.Release()
	}
	if c.boxScroll.Top() == top && c.boxScroll.Bar().Lit() == lit {
		return false
	}
	c.shelf.changed()
	return true
}

// spanStyles caches widget span styles for one look and makes each style the first time a span with that style is drawn
type spanStyles struct {
	look theme.ID
	made map[spanStyle]lipgloss.Style
}

// spanStyle is the key for a span style: the role and the text attributes
type spanStyle struct {
	role                                  protocolv1.Role
	bold, dim, italic, underline, inverse bool
}

func (s *spanStyles) of(span *protocolv1.Span, t theme.Theme) lipgloss.Style {
	if s.made == nil || s.look != t.ID() {
		s.look, s.made = t.ID(), map[spanStyle]lipgloss.Style{}
	}
	kind := spanStyle{role: span.GetRole(), bold: span.GetBold(), dim: span.GetDim(), italic: span.GetItalic(), underline: span.GetUnderline(),
		inverse: span.GetInverse()}
	if style, ok := s.made[kind]; ok {
		return style
	}
	style := lipgloss.NewStyle().Foreground(roleColor(kind.role, t)).Bold(kind.bold).Faint(kind.dim).Italic(kind.italic).Underline(kind.underline).
		Reverse(kind.inverse)
	s.made[kind] = style
	return style
}

// roleColor returns the theme color for a span role, or the text color when the span has no role
func roleColor(role protocolv1.Role, t theme.Theme) color.Color {
	switch role {
	case protocolv1.Role_ROLE_PRIMARY:
		return t.Ice
	case protocolv1.Role_ROLE_ACCENT:
		return t.Accent
	case protocolv1.Role_ROLE_MUTED:
		return t.TextDim
	case protocolv1.Role_ROLE_LABEL:
		return t.SteelBright
	case protocolv1.Role_ROLE_OK:
		return t.Alive
	case protocolv1.Role_ROLE_ERROR:
		return t.Alarm
	case protocolv1.Role_ROLE_WARN:
		return t.Pulse
	}
	return t.Text
}
