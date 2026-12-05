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
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// A widget shown: where it is, its state as its extension last answered it, the lines it last rendered and what was drawn of them
type widgetCard struct {
	shelf     *widgets
	extension string
	spec      *protocolv1.Widget
	key       string
	// Key its extension registered it under, which every call of it names
	registered string
	// Shown over the windows rather than around the transcript, as it opened
	overlay bool
	// Its open call answered with its first state, before which it is neither rendered nor handed keys
	ready bool
	state []byte
	view  *protocolv1.WidgetView
	// Its first lines came, and why its last call failed, shown in its place
	drawn  bool
	failed string
	// Size last asked of the extension, and the renders sent and the newest of them that landed, so an older answer never replaces a newer
	askC, askR   int
	sent, landed uint64
	// Refreshing on its interval, what ends the run of refreshes going now, a call that changes its state under way, and the keys pressed
	// meanwhile to hand over after it
	ticking  bool
	halt     context.CancelFunc
	changing bool
	pending  []*protocolv1.Key
	closed   bool
	// When it opened, which its spinner turns from while its first lines are on their way, and the frame of the spinner last drawn
	opened time.Time
	spun   int
	// Count that moves each time what it shows changed, and what was drawn of it: its lines, its box and its view
	version          uint64
	lines, box, text drawing
}

// What was drawn of a widget: at what size, in what look and of which version of what it shows
type drawing struct {
	set        bool
	cols, rows int
	look       theme.ID
	version    uint64
	lines      []string
	text       string
	// inset is the number of columns between the box border and its lines.
	inset int
}

// Whether the drawing was made at the size, in the look and of the version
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

// What the widget is, and the key that closes it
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

// Size of the window of a modal widget: its own width or seven tenths of the screen, six tenths of the screen tall
func (c *widgetCard) MinSize() (int, int) {
	w, h := c.shelf.kit.WM.Size()
	width := int(c.spec.GetWidth())
	if width <= 0 {
		width = w * 7 / 10
	}
	return min(width, max(w-8, 20)), max(h*6/10, 8)
}

// Whether the widget takes the keys pressed over it: it says it does and its last call did not fail
func (c *widgetCard) takes() bool { return c.spec.GetInput() && c.failed == "" }

// A widget opening or whose first lines are on their way, which a spinner stands in for
func (c *widgetCard) loading() bool { return !c.drawn && c.failed == "" && !c.closed }

// A modal widget that is loading, its spinner turned by the window manager
func (c *widgetCard) waiting() bool { return c.overlay && c.loading() }

// Draws the spinner again each time it turns while the first lines are on their way
func (c *widgetCard) Animate(float64) bool { return c.waiting() && c.turned() }

// Keeps the frames coming while the spinner turns
func (c *widgetCard) Awake() bool { return c.waiting() }

// Whether the spinner moved on to another frame since it was last drawn, the frame it moved to kept
func (c *widgetCard) turned() bool {
	frame := cards.SpinFrame(c.opened)
	if frame == c.spun {
		return false
	}
	c.spun = frame
	return true
}

// Line a spinner and the word loading make while the widget loads
func (c *widgetCard) spinner(t theme.Theme) string { return cards.Spinning(cards.Loading, c.opened, t) }

// Place of an ambient widget around the transcript
func (c *widgetCard) place() string { return cmp.Or(places[c.spec.GetZone()], toolsapp.TopRight) }

// How often the widget refreshes, never when zero
func (c *widgetCard) every() time.Duration { return c.spec.GetRefresh().AsDuration() }

// Something the widget shows changed: what was drawn of it is drawn again, around the transcript too for an ambient one
func (c *widgetCard) redraw() {
	c.version++
	if !c.overlay {
		c.shelf.changed()
	}
}

// Shows why the widget's last call failed in its place, the keys pressed meanwhile let go of
func (c *widgetCard) fail(reason string) {
	c.failed, c.pending = strs.Line(reason), nil
	c.redraw()
}

// Has the extension render the widget at a size it was not asked for yet, once for each size, the size kept while it opens for its first
// render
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
				c.fail(tui.Reason(err))
				return nil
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

// What a run of refreshes starts from: the widget it refreshes, the state it holds and the lines drawn of that state at the size, why its
// last call failed as it shows it, and how it refreshes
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

// What one refresh came to: the state its tick answered and whether the widget stays open, the lines rendered of that state at the size, and
// why the tick or the render failed
type answer struct {
	state          []byte
	open           bool
	view           *protocolv1.WidgetView
	rendered       bool
	ticked, failed error
}

// Starts refreshing the widget on its interval from what it holds now, the run of refreshes going before ended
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

// Starts refreshing the widget, or has the call that changes its state under way start it as it lands
func (c *widgetCard) begin() {
	if c.changing {
		c.ticking = c.every() > 0
		return
	}
	c.start()
}

// Ends the run of refreshes going now, the widget refreshing again once a run starts
func (c *widgetCard) pause() {
	if c.halt != nil {
		c.halt()
		c.halt = nil
	}
}

// Starts the refreshing again from what the widget holds now, once what it holds changed while it refreshes and no call changes its state
func (c *widgetCard) rearm() {
	if c.ticking && !c.changing {
		c.start()
	}
}

// Refreshes a widget on its interval off the UI loop until the run is ended: its tick when it answers one, then its lines at the size. A
// refresh that changed nothing it holds or shows, or failed as it shows already, goes no further. Any other goes to the UI loop, which ends
// the run and starts the next from what the widget holds then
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

// Whether a refresh changed what the widget holds or shows from what its run started from, or failed otherwise than the widget shows
func (got answer) news(from outset) bool {
	switch {
	case got.ticked != nil || !got.open || !bytes.Equal(got.state, from.state):
		return true
	case got.failed != nil:
		return strs.Line(tui.Reason(got.failed)) != from.failed
	case !got.rendered:
		return false
	}
	return from.failed != "" || !proto.Equal(got.view, from.view)
}

// Takes what a refresh came to, unless its run was ended meanwhile: the state it answered, then the lines it rendered while the widget is
// still the size they were asked at, otherwise its lines asked for again at the size it is now. A tick that failed shows why and stops the
// refreshing until the widgets are read again. Any other refresh starts the next run from what the widget holds now
func (c *widgetCard) refreshed(ctx context.Context, from outset, got answer) tea.Cmd {
	switch {
	case ctx.Err() != nil || c.closed:
		return nil
	case got.ticked != nil:
		c.pause()
		c.ticking = false
		c.fail(tui.Reason(got.ticked))
		return nil
	case !got.open:
		return c.close()
	}
	moved := !bytes.Equal(got.state, c.state)
	c.state = got.state
	var cmd tea.Cmd
	switch {
	case got.failed != nil:
		c.fail(tui.Reason(got.failed))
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

// Runs a call that answers the widget's next state, one at a time, its refreshing paused meanwhile: the state it answers kept and the lines
// rendered again, the widget closed when it says so, then the next key pressed meanwhile handed over and the refreshing started again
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
				c.fail(tui.Reason(err))
				c.rearm()
				return nil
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

// Hands a key to the widget once no other call changes its state, the keys in the order they were pressed
func (c *widgetCard) press(key *protocolv1.Key) tea.Cmd {
	c.pending = append(c.pending, key)
	return c.pressed()
}

// Hands the next key pressed to the widget when it opened and no other call changes its state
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

// Takes the widget off the screen, its refreshing ended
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

// Lets go of the widget: its refreshing ends and the shelf holds it no longer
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

// Told it lost the input: once the window manager is done with what took it, a widget no longer shown is let go of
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

// A key pressed over the widget: the interrupt key always closes it, the close keys close one that takes no keys, and every other key goes
// to one that takes them
func (c *widgetCard) pressKey(press tea.KeyPressMsg) tea.Cmd {
	bound := c.shelf.kit.Env.Keys.Lookup([]string{keys.Palette, keys.Panel}, press)
	closes := slices.Contains(bound, "palette.close") || slices.Contains(bound, "panel.close")
	switch {
	case slices.Contains(bound, "interrupt"), !c.takes() && closes:
		return c.close()
	case !c.takes():
		return nil
	}
	return c.press(keyOf(press))
}

// Key as widgets read it: the text it typed, and its name such as esc, enter or up without its modifiers
func keyOf(press tea.KeyPressMsg) *protocolv1.Key {
	key := press.Key()
	bare := key
	bare.Mod = 0
	return &protocolv1.Key{Text: key.Text, Name: bare.Keystroke(), Ctrl: key.Mod.Contains(tea.ModCtrl), Alt: key.Mod.Contains(tea.ModAlt),
		Shift: key.Mod.Contains(tea.ModShift)}
}

// View sets the widget's lines at space.Lead, like the text in every other window, and the extension lays them out in the columns after
// space.Lead.
func (c *widgetCard) View(width, height int) string {
	t := c.shelf.kit.Env.Theme
	cols := max(width-space.Lead, 1)
	c.fit(cols, height)
	if c.waiting() {
		return lead + c.spinner(t)
	}
	if !c.text.of(width, height, t.ID(), c.seen()) {
		lines := slices.Clone(c.linesAt(cols, height, t))
		for i, line := range lines {
			lines[i] = lead + line
		}
		c.text = drawing{set: true, cols: width, rows: height, look: t.ID(), version: c.seen(), text: strings.Join(lines, "\n")}
	}
	return c.text.text
}

// lead is the run of blanks that sets a widget's lines at space.Lead.
var lead = strings.Repeat(" ", space.Lead)

// Line breaks and tabs of the text of a span, each made a space so the span stays on its line
var flat = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ")

// Lines of the widget at most the size, each span in the style of its role and each picture drawn by the kit in the rows it needs from
// its line on, or why its last call failed, kept until what it shows, the size or the look changes, or a picture it draws came ready
func (c *widgetCard) linesAt(cols, rows int, t theme.Theme) []string {
	g := c.shelf.kit.Env.Graphics
	if c.lines.of(cols, rows, t.ID(), c.seen()) {
		return c.lines.lines
	}
	var out []string
	if c.failed != "" {
		out = cards.WrapStyled(c.Title()+": "+c.failed, cols, t.Alarm)
		out = out[:min(len(out), rows)]
	} else {
		for _, line := range c.view.GetLines() {
			if len(out) >= rows {
				break
			}
			if picture := line.GetPicture(); len(picture) > 0 {
				if g != nil && !t.Plain {
					drawn, _ := g.Picture(picture).Rows(cols, rows-len(out), t.Surface)
					out = append(out, drawn...)
				}
				continue
			}
			var b strings.Builder
			for _, span := range line.GetSpans() {
				b.WriteString(c.shelf.spanStyles.of(span, t).Render(flat.Replace(ansi.Strip(span.GetText()))))
			}
			out = append(out, render.Truncate(b.String(), cols, t))
		}
	}
	c.lines = drawing{set: true, cols: cols, rows: rows, look: t.ID(), version: c.seen(), lines: out}
	return out
}

// Count that moves each time what the widget shows changed, the pictures the kit laid out for it coming ready among that
func (c *widgetCard) seen() uint64 { return c.version + c.shelf.kit.Env.Graphics.Laid() }

// Framed box of an ambient widget at most the columns and rows, its command in the top edge and a spinner in it while it loads, its lines
// set off from the border by the inset every frame keeps: space.InsetX columns, space.CompactInsetX on a narrow terminal, and space.InsetY
// rows, which a box too short to show a line otherwise goes without. None for one that shows nothing, or where there is no room for one
func (c *widgetCard) boxAt(cols, rows int, t theme.Theme) []string {
	width := int(c.spec.GetWidth())
	if width <= 0 {
		width = ambientWidth
	}
	width = min(width, cols-2)
	mx, my := space.InsetX, space.InsetY
	if screen, _ := c.shelf.kit.WM.Size(); screen <= space.CompactCols {
		mx = space.CompactInsetX
	}
	if rows-2-2*my < 1 {
		my = 0
	}
	inner, across := rows-2-2*my, width-2-2*mx
	if width < narrowest || inner < 1 || across < 1 {
		return nil
	}
	c.fit(across, inner)
	if c.box.of(width, inner, t.ID(), c.seen()) && c.box.inset == mx {
		return c.box.lines
	}
	lines := []string{c.spinner(t)}
	if !c.loading() {
		lines = c.linesAt(across, inner, t)
	}
	var out []string
	if len(lines) > 0 {
		height := len(lines) + 2 + 2*my
		buf := uv.NewBuffer(width, height)
		paint := cards.NewPainter(buf, t)
		paint.Panel(0, 0, width, height, c.Title(), 1)
		paint.Lines(1+mx, 1+my, across, len(lines), lines)
		out = make([]string, height)
		for y := range out {
			out[y] = buf.Line(y).Render()
		}
	}
	c.box = drawing{set: true, cols: width, rows: inner, look: t.ID(), version: c.seen(), lines: out, inset: mx}
	return out
}

// Styles of the spans of widgets in one look, each made the first time a span of its kind is drawn
type spanStyles struct {
	look theme.ID
	made map[spanStyle]lipgloss.Style
}

// What the style of a span is made of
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

// Color of the theme a role of a span takes, the text color for a span that names none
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
