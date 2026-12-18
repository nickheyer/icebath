package cards

import (
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/wheel"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// PageSpec configures a scrollable text page card with optional picture header, actions, and animation.
type PageSpec struct {
	Title, Key string
	// Picture is an optional image rendered above the text lines, or nil if omitted.
	Picture *gfx.Picture
	// Lines returns styled lines for width w; static header lines should remain constant while dynamic content appends at the end.
	Lines func(w int) []string
	// Context is the page's primary keymap context; Actions maps action IDs to handlers.
	Context string
	Actions map[string]func(p *Page) tea.Cmd
	// Hints returns footer action hints for the page's custom actions.
	Hints func(p *Page) []wm.Hint
	// Follow pins scrolling to the bottom while positioned at the end.
	Follow bool
	// Fitted indicates lines are pre-wrapped to width, wrapping only lines that exceed textWidth.
	Fitted bool
	// Frame returns the current animation frame and whether animation is active.
	Frame func() (frame int, moving bool)
	// Init runs when the page is first initialized.
	Init func(p *Page) tea.Cmd
	// Closed runs when the page is removed from its hub or the hub closes.
	Closed func(p *Page) tea.Cmd
}

// pageShot caches rendered viewport rows, wrapped question lines, and fitted row strings.
type pageShot struct {
	ok       bool
	w, h, n  int
	top      int
	ask      *question
	look     look
	up, down string
	lit      ScrollPart
	window   []string
	view     string
	said     []string
	saidW    int
	saidAsk  *question
	saidLook look
	saidOK   bool
	fits     map[string]string
	fitW     int
	fitLook  look
	fitOK    bool
}

// Page is a scrollable text card supporting line wrapping, pictures, and inline confirmation prompts.
type Page struct {
	env  *Env
	spec PageSpec
	top  int
	// pinned tracks whether the viewport stays anchored at the bottom as lines grow.
	pinned bool
	// n, h, and sight track total rows, body height, and visible rows above any tall confirmation prompt.
	n, h, sight int
	// w is the last painted width; bar reports whether content overflows vertically.
	w   int
	bar bool
	// grip tracks scrollbar pointer hover and drag state.
	grip Grip
	// lost counts lines trimmed from the top since the last render (via Dropped).
	lost int
	// frame is the last rendered animation frame.
	frame int
	// ask stores the active inline confirmation prompt, or nil.
	ask *question
	// hosted reports whether the page is inside a Hub that renders its footer.
	hosted bool
	// loaded and read* fields cache the last Lines read state to avoid redundant fetches.
	loaded    bool
	read      uint64
	readW     int
	readH     int
	readFrame int
	readAt    time.Time
	// said, parts, wrapW, text, and rows cache wrapped lines and combined picture+text rows.
	said  []string
	parts [][]string
	wrapW int
	text  []string
	rows  []string
	// shot caches the rendered view; side caches scrollbar compositing.
	shot  pageShot
	side  render.Scrolled
	turns *wheel.Wheel
}

// PageChange runs a state mutation on the targeted Page via the UI loop.
type PageChange struct {
	Page   *Page
	Change func() tea.Cmd
}

func (c PageChange) Addressee() wm.Card { return c.Page }

// Window manager interfaces implemented by Page.
var _ interface {
	wm.Card
	wm.Keyed
	wm.Contexter
	wm.Hinter
	wm.Statuser
	wm.Selectable
	wm.Grabber
	wm.Hoverer
	wm.Animator
	wm.Waker
} = (*Page)(nil)

// NewPage creates a Page from spec, pinned to the bottom when Follow is true.
func NewPage(env *Env, spec PageSpec) *Page {
	return &Page{env: env, spec: spec, pinned: spec.Follow}
}

func (p *Page) Title() string    { return p.spec.Title }
func (p *Page) Key() string      { return p.spec.Key }
func (p *Page) Selectable() bool { return true }

// Sweeps returns the text of row y: a body row's from past its left margin to short of the scrollbar rail, and a footer row's whole.
func (p *Page) Sweeps(y int, spans []wm.Span) []wm.Span {
	if y >= 0 && y < min(p.h, p.sight) {
		return append(spans, wm.Span{From: len(leadPad), To: lineWidth(p.w)})
	}
	return append(spans, allText)
}

// Retitle updates the page title displayed in its hub breadcrumb trail.
func (p *Page) Retitle(title string) { p.spec.Title = title }

func (p *Page) Init() tea.Cmd {
	if p.spec.Init != nil {
		return p.spec.Init(p)
	}
	return nil
}

// Closed runs spec.Closed when the page leaves its hub.
func (p *Page) Closed() tea.Cmd {
	if p.spec.Closed != nil {
		return p.spec.Closed(p)
	}
	return nil
}

// Confirm displays an inline confirmation prompt along the bottom.
func (p *Page) Confirm(q Question, yes func() tea.Cmd) { p.ask = &question{Question: q, yes: yes} }

// host marks the page as hosted by a Hub and invalidates its cached view.
func (p *Page) host() {
	if !p.hosted {
		p.hosted, p.shot.ok = true, false
	}
}

// prompting reports whether an inline confirmation prompt is active.
func (p *Page) prompting() bool { return p.ask != nil }

// prompted returns wrapped lines for the active confirmation prompt, or nil.
func (p *Page) prompted(w int) []string {
	if p.ask == nil {
		return nil
	}
	return p.ask.lines(w, p.env.Theme)
}

func (p *Page) Contexts() []string {
	if p.ask != nil {
		return []string{keys.Confirm}
	}
	if p.spec.Context != "" {
		return []string{p.spec.Context, keys.List}
	}
	return []string{keys.List}
}

func (p *Page) Hints() []wm.Hint {
	if p.ask != nil {
		return p.ask.hints()
	}
	if p.spec.Hints == nil {
		return nil
	}
	return p.spec.Hints(p)
}

// Status returns the count of hidden lines above and below the viewport.
func (p *Page) Status() string {
	above, below := p.top, p.n-p.top-p.h
	if p.h <= 0 || (above <= 0 && below <= 0) {
		return ""
	}
	return wm.HiddenText(above, max(below, 0))
}

// End pins scrolling to the bottom of the page.
func (p *Page) End() { p.pinned = true }

// Dropped records lines trimmed from the top so unpinned scroll positions stay anchored.
func (p *Page) Dropped(rows int) { p.lost += rows }

// Animate advances the animation frame and reports whether it changed.
func (p *Page) Animate(float64) bool {
	if p.spec.Frame == nil {
		return false
	}
	frame, _ := p.spec.Frame()
	if frame == p.frame {
		return false
	}
	p.frame = frame
	return true
}

// Awake reports whether the page is actively animating.
func (p *Page) Awake() bool {
	if p.spec.Frame == nil {
		return false
	}
	_, moving := p.spec.Frame()
	return moving
}

// gutter builds the Scrollbar state with paging shortcuts and pointer state.
func (p *Page) gutter() Scrollbar {
	return p.grip.On(Scrollbar{Height: p.h, Total: p.n, Offset: p.top, Visible: p.h, Up: p.env.Keys.First("list.page.up"),
		Down: p.env.Keys.First("list.page.down")})
}

// onBar reports whether (x, y) is on the scrollbar rail within visible rows.
func (p *Page) onBar(x, y int) bool {
	return p.bar && p.ask == nil && x >= p.w-space.Rail && y >= 0 && y < min(p.h, p.sight)
}

// Grabs reports whether pressing (x, y) grabs the scrollbar thumb.
func (p *Page) Grabs(x, y int) bool { return p.onBar(x, y) && p.gutter().OnTrack(y) }

// Hover updates scrollbar hover state and reports whether it changed.
func (p *Page) Hover(x, y int) bool { return p.grip.Hover(p.gutter(), y, p.onBar(x, y)) }

// Wheels reports whether wheel scrolling at (x, y) scrolls the page.
func (p *Page) Wheels(x, y int) bool { return p.bar && y >= 0 && y < min(p.h, p.sight) }

// moveTo scrolls to line top and updates Follow pinning if at the bottom.
func (p *Page) moveTo(top int) {
	last := max(p.n-p.h, 0)
	p.top = min(max(top, 0), last)
	p.pinned = p.spec.Follow && p.top == last
}

// click handles clicks on scrollbar caps or track.
func (p *Page) click(x, y int) {
	if !p.onBar(x, y) {
		return
	}
	switch hit, top := p.grip.Press(p.gutter(), y); hit {
	case ScrollPageUp:
		p.scroll("list.page.up")
	case ScrollPageDown:
		p.scroll("list.page.down")
	case ScrollJump:
		p.moveTo(top)
	}
}

// moves reports whether msg only scrolls the page without altering shared state.
func (p *Page) moves(msg tea.Msg) bool {
	switch msg := msg.(type) {
	case tea.MouseClickMsg, tea.MouseMotionMsg, tea.MouseReleaseMsg, tea.MouseWheelMsg:
		return true
	case wm.ActionMsg:
		if _, own := p.spec.Actions[msg.ID]; own || p.ask != nil {
			return false
		}
		switch msg.ID {
		case "list.down", "list.up", "list.page.down", "list.page.up", "list.top", "list.bottom":
			return true
		}
	}
	return false
}

func (p *Page) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	if !p.moves(msg) {
		Stir()
	}
	switch msg := msg.(type) {
	case PageChange:
		if msg.Change != nil {
			return p, msg.Change()
		}
	case tea.MouseClickMsg:
		if msg.Button == tea.MouseLeft && p.ask == nil {
			p.click(msg.X, msg.Y)
		}
	case tea.MouseMotionMsg:
		if top, held := p.grip.Drag(p.gutter(), msg.Y, msg.Button == tea.MouseLeft); held {
			p.moveTo(top)
		}
	case tea.MouseReleaseMsg:
		p.grip.Release()
	case wm.FocusMsg:
		if !msg.Focused {
			p.ask = nil
		}
	case wm.ActionMsg:
		if q := p.ask; q != nil {
			p.ask = nil
			if msg.ID == "confirm.yes" && q.yes != nil {
				return p, q.yes()
			}
			return p, nil
		}
		if fn, ok := p.spec.Actions[msg.ID]; ok {
			return p, fn(p)
		}
		p.scroll(msg.ID)
	case tea.MouseWheelMsg:
		if msg.Y >= p.sight {
			return p, nil
		}
		if step := wheelStep(&p.turns, msg); step != 0 {
			p.moveTo(p.top + step)
		}
	}
	return p, nil
}

// scroll handles list navigation actions on the page.
func (p *Page) scroll(id string) {
	last := max(p.n-p.h, 0)
	switch id {
	case "list.down":
		p.top++
	case "list.up":
		p.top--
	case "list.page.down":
		p.top += max(p.h-1, 1)
	case "list.page.up":
		p.top -= max(p.h-1, 1)
	case "list.top":
		p.top = 0
	case "list.bottom":
		p.top = last
	default:
		return
	}
	p.top = min(max(p.top, 0), last)
	p.pinned = p.spec.Follow && p.top == last
}

// pageLeast is the minimum width passed to PageSpec.Lines before re-wrapping.
const pageLeast = 8

// wrapped fetches and wraps lines for width w, reusing unchanged cached lines.
func (p *Page) wrapped(w int) []string {
	if p.spec.Lines == nil && p.spec.Picture == nil {
		return nil
	}
	if p.loaded && p.read == news.Load() && p.readW == w && p.readH == p.h && p.readFrame == p.frame && time.Since(p.readAt) < time.Second {
		return p.rows
	}
	p.loaded, p.read, p.readW, p.readH, p.readFrame, p.readAt = true, news.Load(), w, p.h, p.frame, time.Now()
	width := textWidth(w)
	var said []string
	if p.spec.Lines != nil {
		said = p.spec.Lines(max(width, pageLeast))
	}
	picture := p.pictured(width, len(said))
	// Reuse cached wrapped rows for unchanged lines; wrap fitted lines only when they exceed width.
	if p.wrapW != width || !slices.Equal(said, p.said) {
		carried := said
		hasANSI := len(said) > 1 && slices.ContainsFunc(said, func(s string) bool { return strings.Contains(s, "\x1b[") })
		if hasANSI {
			carried = render.Carry(slices.Clone(said))
		}
		parts := make([][]string, len(carried))
		text := make([]string, 0, len(carried))
		for i, line := range carried {
			switch {
			case !hasANSI && p.wrapW == width && i < len(p.said) && p.said[i] == line:
				parts[i] = p.parts[i]
			case line == "":
				parts[i] = []string{""}
			case p.spec.Fitted && ansi.StringWidth(line) <= width:
				parts[i] = []string{line}
			default:
				parts[i] = wrapWords(line, width)
			}
			text = append(text, parts[i]...)
		}
		p.said, p.parts, p.wrapW, p.text = slices.Clone(said), parts, width, text
	}
	if rows := slices.Concat(picture, p.text); !slices.Equal(p.rows, rows) {
		p.rows = rows
	}
	return p.rows
}

// pictured renders the optional header picture and trailing gap, returning nil in plain themes.
func (p *Page) pictured(width, lines int) []string {
	if p.spec.Picture == nil || p.env.Theme.Plain {
		return nil
	}
	under := 0
	if lines > 0 {
		under = space.Gap
	}
	room := 20
	if p.h > 0 {
		room = max(p.h-lines-under, 4)
	}
	rows, _ := p.spec.Picture.Rows(width, room, p.env.Theme.Surface)
	if len(rows) == 0 {
		return nil
	}
	return append(rows, make([]string, under)...)
}

// Rows returns the page's row height at width w, including footer padding when standalone.
func (p *Page) Rows(w int) int {
	n := p.n
	if p.h <= 0 {
		n = len(p.wrapped(w))
	}
	if !p.hosted {
		n += footRows
	}
	return n
}

// View renders the visible page rows, scrollbar, and footer (or delegates the footer to a hosting Hub).
func (p *Page) View(w, h int) string {
	if narrow(w) {
		// Clear cached bounds on narrow panes so mouse events cannot hit hidden rows.
		p.w, p.h, p.bar, p.sight, p.shot.ok = w, 0, false, 0, false
		p.grip.Drop()
		return blank(h)
	}
	t := p.env.Theme
	look := lookOf(t)
	lw := lineWidth(w)
	lines := p.wrapped(w)
	if p.lost != 0 {
		if !p.pinned {
			p.top -= p.lost
		}
		p.lost = 0
	}
	s := &p.shot
	full := h
	keep := 0
	var said []string
	if !p.hosted {
		// Reserve footer space; tall confirmation prompts overlay the bottom body rows without relayout.
		keep = footRows
		if p.ask != nil {
			if !s.saidOK || s.saidAsk != p.ask || s.saidW != w || s.saidLook != look {
				s.said, s.saidAsk, s.saidW, s.saidLook, s.saidOK = p.ask.lines(w, t), p.ask, w, look, true
			}
			said = s.said
		}
		h = footBody(h, keep)
	}
	p.n, p.h, p.w = len(lines), h, w
	p.bar = h > 0 && p.n > h
	if !p.bar {
		p.grip.Drop()
	}
	last := max(p.n-h, 0)
	if p.pinned {
		p.top = last
	}
	p.top = min(max(p.top, 0), last)
	shown := lines[p.top:min(p.top+h, len(lines))]
	g := p.gutter()
	if s.ok && s.w == w && s.h == full && s.n == p.n && s.top == p.top && s.ask == p.ask && s.look == look && s.up == g.Up && s.down == g.Down &&
		s.lit == g.Lit() && slices.Equal(s.window, shown) {
		return s.view
	}
	if !s.fitOK || s.fitW != lw || s.fitLook != look {
		s.fits = nil
	}
	fits := make(map[string]string, h)
	out := make([]string, 0, h)
	for _, line := range shown {
		fitted, ok := s.fits[line]
		if !ok {
			fitted = render.Fit(leadPad+line, lw)
		}
		fits[line] = fitted
		out = append(out, fitted)
	}
	s.fits, s.fitW, s.fitLook, s.fitOK = fits, lw, look, true
	for len(out) < h {
		out = append(out, "")
	}
	if p.bar {
		out = p.side.Lay(g, out, w, t)
	}
	view, sight := footed(out, said, full, keep)
	p.sight = sight
	s.ok, s.w, s.h, s.n, s.top, s.ask, s.look, s.up, s.down, s.lit = true, w, full, p.n, p.top, p.ask, look, g.Up, g.Down, g.Lit()
	s.window, s.view = slices.Clone(shown), view
	return view
}
