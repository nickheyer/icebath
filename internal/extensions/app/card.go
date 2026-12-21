package app

import (
	"bytes"
	"cmp"
	"context"
	"image/color"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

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

// widgetCard renders an open extension widget, tracking its state, rendered lines, drawings cache, and refresh timer.
type widgetCard struct {
	shelf     *widgets
	extension string
	spec      *protocolv1.Widget
	key       string
	// Registered widget key used in all widget RPC calls.
	registered string
	// True for modal overlay widgets; false for ambient widgets around the transcript.
	overlay bool
	// True once Open returns the initial state, and keys are dropped until then.
	ready bool
	state []byte
	view  *protocolv1.WidgetView
	// drawn tracks whether initial lines have arrived; failed holds the last call error shown in place of content.
	drawn  bool
	failed string
	// Last requested dimensions and render sequence counters to discard out-of-order responses.
	askC, askR   int
	sent, landed uint64
	// Active refresh loop state and queued key presses while a state-mutating call is in flight.
	ticking  bool
	halt     context.CancelFunc
	changing bool
	pending  []*protocolv1.Key
	closed   bool
	// Timestamp when opened and last drawn spinner frame while loading.
	opened time.Time
	spun   int
	// Content version counter and cached line, box, and text renderings.
	version          uint64
	lines, box, text drawing
	// Scrollbar state and wheel accumulators for modal and ambient widgets.
	scroll, boxScroll toolsapp.Scroller
	turns, boxTurns   *wheel.Wheel
}

// drawing caches rendered widget lines for a given size, theme, and content version.
type drawing struct {
	set        bool
	cols, rows int
	look       theme.ID
	version    uint64
	lines      []string
	// Horizontal inset inside the box, first visible line index, and highlighted scrollbar part.
	inset int
	top   int
	lit   render.ScrollPart
}

// of reports whether d matches cols, rows, look, and version.
func (d drawing) of(cols, rows int, look theme.ID, version uint64) bool {
	return d.set && d.cols == cols && d.rows == rows && d.look == look && d.version == version
}

func (c *widgetCard) Title() string { return "/" + c.spec.GetId() }
func (c *widgetCard) Key() string   { return c.key }
func (c *widgetCard) Glyph() string { return c.shelf.kit.Env.Theme.Glyphs.Ext }
func (c *widgetCard) Init() tea.Cmd { return nil }
func (c *widgetCard) Raw() bool     { return true }

// Sticky keeps modal widgets open beneath newer overlays until closed explicitly.
func (c *widgetCard) Sticky() bool { return true }

// Status returns the widget help line and close shortcut hint.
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

// MinSize returns the modal widget dialog dimensions centered on large screens or full-screen on small ones.
func (c *widgetCard) MinSize() (int, int) {
	return cards.DialogSize(c.shelf.kit.WM.Size, max(int(c.spec.GetWidth()), 0), 0)
}

// takes reports whether the widget accepts key input and is not currently in a failed state.
func (c *widgetCard) takes() bool { return c.spec.GetInput() && c.failed == "" }

// loading reports whether the widget is still awaiting its initial render.
func (c *widgetCard) loading() bool { return !c.drawn && c.failed == "" && !c.closed }

// waiting reports whether a modal widget is still loading so the window manager drives its spinner.
func (c *widgetCard) waiting() bool { return c.overlay && c.loading() }

// Animate advances the loading spinner frame while initial content is pending.
func (c *widgetCard) Animate(float64) bool { return c.waiting() && c.turned() }

// Awake reports whether the loading spinner needs continuous animation frames.
func (c *widgetCard) Awake() bool { return c.waiting() }

// turned advances the spinner frame and reports whether it changed since the last draw.
func (c *widgetCard) turned() bool {
	frame := cards.SpinFrame(c.opened)
	if frame == c.spun {
		return false
	}
	c.spun = frame
	return true
}

// spinner returns the loading spinner line.
func (c *widgetCard) spinner(t theme.Theme) string { return cards.Spinning(cards.Loading, c.opened, t) }

// place returns the ambient widget zone around the transcript.
func (c *widgetCard) place() string { return cmp.Or(places()[c.spec.GetZone()], toolsapp.TopRight) }

// every returns the widget refresh interval, or zero if auto-refresh is disabled.
func (c *widgetCard) every() time.Duration { return c.spec.GetRefresh().AsDuration() }

// redraw increments the content version and notifies the shelf for ambient widgets.
func (c *widgetCard) redraw() {
	c.version++
	if !c.overlay {
		c.shelf.changed()
	}
}

// fail records the failure reason, drops pending keys, and displays a toast notification for new error messages.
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

// fit records new dimensions and triggers a re-render if the widget is ready.
func (c *widgetCard) fit(cols, rows int) {
	if c.closed || cols <= 0 || rows <= 0 || cols == c.askC && rows == c.askR {
		return
	}
	c.askC, c.askR = cols, rows
	if c.ready {
		go c.shelf.kit.Apply(c.render)
	}
}

// render requests updated widget lines at the latest dimensions, ignoring stale responses and rearming refresh.
func (c *widgetCard) render() tea.Cmd {
	if c.closed || !c.ready || c.askC <= 0 || c.askR <= 0 {
		return nil
	}
	c.sent++
	sent := c.sent
	request := &extensionsv1.RenderWidgetRequest{Extension: c.extension, Id: c.registered, State: c.state, Cols: int32(c.askC), Rows: int32(c.askR)}
	ctx, service := c.shelf.kit.Env.Ctx, c.shelf.drawn
	return tui.Async(func() func() tea.Cmd {
		response, err := service.Render(ctx, request)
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

// outset captures widget state at the start of a background refresh cycle.
type outset struct {
	service    extensionsv1connect.WidgetServiceClient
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

// answer holds the result of one background tick and render cycle.
type answer struct {
	state          []byte
	open           bool
	view           *protocolv1.WidgetView
	rendered       bool
	ticked, failed error
}

// start cancels any active refresh loop and starts a new periodic refresh loop from the current state.
func (c *widgetCard) start() {
	c.pause()
	if c.every() <= 0 || c.closed || !c.ready {
		c.ticking = false
		return
	}
	c.ticking = true
	ctx, halt := context.WithCancel(c.shelf.kit.Env.Ctx)
	c.halt = halt
	go refreshes(ctx, c, outset{service: c.shelf.drawn, kit: c.shelf.kit, extension: c.extension, id: c.registered, state: c.state, view: c.view,
		cols: c.askC, rows: c.askR, failed: c.failed, tick: c.spec.GetTick(), every: max(c.every(), shortest)})
}

// begin starts widget refreshing unless a state-mutating call is in flight (which rearms on completion).
func (c *widgetCard) begin() {
	if c.changing {
		c.ticking = c.every() > 0
		return
	}
	c.start()
}

// pause cancels the active background refresh loop.
func (c *widgetCard) pause() {
	if c.halt != nil {
		c.halt()
		c.halt = nil
	}
}

// rearm restarts the refresh loop if ticking is enabled and no state change is in flight.
func (c *widgetCard) rearm() {
	if c.ticking && !c.changing {
		c.start()
	}
}

// refreshes polls Tick and Render off the UI thread on interval until state, view, or error status changes, then dispatches to UI.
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
			response, err := from.service.Tick(ctx, &extensionsv1.TickWidgetRequest{Extension: from.extension, Id: from.id, State: from.state})
			got.ticked, got.state, got.open = err, response.GetState().GetState(), response.GetState().GetOpen()
		}
		if got.ticked == nil && got.open && from.cols > 0 && from.rows > 0 {
			response, err := from.service.Render(ctx, &extensionsv1.RenderWidgetRequest{Extension: from.extension, Id: from.id,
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

// news reports whether got introduces a new state, view, or error compared to from.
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

// refreshed applies a background refresh result on the UI thread, closing on open=false, reporting errors, and restarting the refresh loop.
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
		// Advance sent/landed past earlier in-flight renders so stale responses are discarded.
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

// change serializes state-mutating widget calls, pausing background refreshes while in flight and flushing queued key presses afterward.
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

// press queues key and dispatches it once no state-mutating call is active.
func (c *widgetCard) press(key *protocolv1.Key) tea.Cmd {
	c.pending = append(c.pending, key)
	return c.pressed()
}

// pressed dispatches the next queued key if ready and idle.
func (c *widgetCard) pressed() tea.Cmd {
	if c.changing || c.closed || !c.ready || len(c.pending) == 0 {
		return nil
	}
	key := c.pending[0]
	c.pending = c.pending[1:]
	service, extension, id := c.shelf.drawn, c.extension, c.registered
	return c.change(func(ctx context.Context, state []byte) (*protocolv1.WidgetState, error) {
		response, err := service.Press(ctx, &extensionsv1.PressWidgetRequest{Extension: extension, Id: id, State: state, Key: key})
		return response.GetState(), err
	})
}

// close dismisses the widget and stops its refresh loop.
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

// forget stops refreshing and removes the widget from the shelf.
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

// gone removes the widget from the shelf after focus loss if the window manager no longer shows it.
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
			return c, c.press(&protocolv1.Key{Text: msg.Content, Paste: true})
		}
	}
	return c, nil
}

// pressKey handles key events: interrupt always closes; non-input widgets close on close keys and scroll on navigation keys;
// input-enabled widgets forward all other keys to the extension.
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

// Grabs reports whether a pointer press at (x, y) grabs the scrollbar thumb.
func (c *widgetCard) Grabs(x, y int) bool { return c.scroll.Grabs(x, y) }

// Hover highlights the scrollbar part under (x, y) and reports whether hover state changed.
func (c *widgetCard) Hover(x, y int) bool { return c.scroll.Hover(x, y) }

// keyNames maps the names the terminal gives keys to the names protocolv1.Key.name uses where the two differ: page down, and the
// keypad keys that type a character, which the protocol names by that character.
var keyNames = map[string]string{"pgdown": "pgdn", "equal": "=", "mul": "*", "plus": "+", "comma": ",", "minus": "-", "period": ".",
	"div": "/", "sep": ","}

// keyOf converts a Bubble Tea key press into a protocol Key message, named in the protocol's vocabulary.
func keyOf(press tea.KeyPressMsg) *protocolv1.Key {
	key := press.Key()
	bare := key
	bare.Mod = 0
	name := bare.Keystroke()
	if named, ok := keyNames[name]; ok {
		name = named
	} else if utf8.RuneCountInString(name) == 1 {
		name = strings.ToLower(name)
	}
	return &protocolv1.Key{Text: key.Text, Name: name, Ctrl: key.Mod.Contains(tea.ModCtrl), Alt: key.Mod.Contains(tea.ModAlt),
		Shift: key.Mod.Contains(tea.ModShift)}
}

// View renders the modal widget padded with space.Lead and space.Rail, adding a scrollbar when wide enough.
func (c *widgetCard) View(width, height int) string {
	t := c.shelf.kit.Env.Theme
	cols, at := width-space.Lead-space.Rail, lead()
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

// lead is the leading blank indent matching space.Lead.
var lead = sync.OnceValue(func() string { return strings.Repeat(" ", space.Lead) })

// flat normalizes newlines and tabs in span text to single spaces so spans stay single-line.
var flat = sync.OnceValue(func() *strings.Replacer { return strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ") })

// linesAt renders and caches styled widget lines and graphics for the given dimensions and theme.
func (c *widgetCard) linesAt(cols, rows int, t theme.Theme) []string {
	g := c.shelf.kit.Env.Graphics
	if c.lines.of(cols, rows, t.ID(), c.seen()) {
		return c.lines.lines
	}
	var out []string
	flatten := flat()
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
			b.WriteString(c.shelf.spanStyles.of(span, t).Render(flatten.Replace(ansi.Strip(span.GetText()))))
		}
		out = append(out, strings.Split(render.Wrap(b.String(), cols), "\n")...)
	}
	c.lines = drawing{set: true, cols: cols, rows: rows, look: t.ID(), version: c.seen(), lines: out}
	return out
}

// seen returns a version counter incorporating both widget updates and newly laid out graphics.
func (c *widgetCard) seen() uint64 { return c.version + c.shelf.kit.Env.Graphics.Laid() }

// boxAt renders an ambient widget panel with inset padding, title, loading spinner, and optional scrollbar, or nil if too small or empty.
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

// boxPointer handles mouse scroll and scrollbar drag events inside an ambient widget box and reports whether the view changed.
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

// spanStyles caches lipgloss styles per span attribute combination for the active theme.
type spanStyles struct {
	look theme.ID
	made map[spanStyle]lipgloss.Style
}

// spanStyle is the cache key for span styling attributes.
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
