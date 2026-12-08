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

// PageSpec describes a page: lines that are read again only when they may have changed, the page's own keys, and whether it follows its
// last line.
type PageSpec struct {
	Title, Key string
	// Picture is drawn above the lines, as large as the page's width and the rows left by the lines allow, the way the kit draws every
	// picture. It is nil when the page has no picture
	Picture *gfx.Picture
	// Lines returns the lines at the given width, styled by the caller. They are read again only when something may have changed them: a
	// card took a message other than the page's own scrolling, the motion's frame moved on, the width changed, or a second passed, for
	// lines that follow the clock. Unchanged lines, such as the same slice returned again, are neither wrapped nor fitted again, so a long
	// page costs only the changed lines. Lines that introduce the page at its top must not change while the page is open, because every line
	// under them moves with them: the page's own content may grow at its end, and work in flight goes in the hub's foot (Hub.Busy), an
	// outcome in a toast
	Lines func(w int) []string
	// Context is the keymap context for the page's own actions, and Actions has those actions by id
	Context string
	Actions map[string]func(p *Page) tea.Cmd
	// Hints returns the buttons for the page's own actions
	Hints func(p *Page) []wm.Hint
	// Follow keeps the last line visible while the page sits at its end, for growing output
	Follow bool
	// Fitted says that the lines come wrapped to their reading width, one row each, so the page shows each line that fits the text width
	// unchanged and wraps only a line wider than that. It suits long output that keeps its own wrapped lines
	Fitted bool
	// Frame returns a moving part's frame on the page, such as a spinner frame, and whether it still moves. The page draws again whenever
	// the frame changes
	Frame func() (frame int, moving bool)
	// Init runs when the page first shows
	Init func(p *Page) tea.Cmd
	// Closed runs when the page leaves its hub, or the hub closes, to stop the page's work
	Closed func(p *Page) tea.Cmd
}

// pageShot keeps a page's visible rows from the last drawing and that drawing's state, while all of it stays the same. It also
// keeps the last wrapped question, and each visible row's last fitting, for that fitting's width and theme.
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

// Page is a card of text lines that scroll with the list keys, such as help, a sign-in in progress or a command's output.
type Page struct {
	env  *Env
	spec PageSpec
	top  int
	// pinned reports whether the page sits at its last line, which keeps it there while it grows
	pinned bool
	// n is the row count and h the rows that show them at the last paint, and sight is the rows that the foot left in sight then, because a
	// question taller than the foot's kept rows covers the page's last rows, which ignore the pointer while covered
	n, h, sight int
	// w is the width at the last paint, and bar reports whether the lines ran past the rows then, beside a scrollbar
	w   int
	bar bool
	// grip is the scrollbar's pointer state: the part under the pointer and the thumb held through a drag
	grip Grip
	// lost is the number of rows that left the top of the lines since the last paint, which Dropped counts
	lost int
	// frame is the motion's last drawn frame
	frame int
	// ask is the question along the bottom, which the keys answer until it is answered
	ask *question
	// hosted reports whether the page is on a hub, which shows the page's question in its own foot
	hosted bool
	// loaded reports whether the lines were read, and the fields after it have the change count, width, height, frame and time of the last
	// read
	loaded    bool
	read      uint64
	readW     int
	readH     int
	readFrame int
	readAt    time.Time
	// said has the last read lines, and parts has each line's wrapped rows at wrapW. text has all the wrapped rows, and rows has the picture's
	// rows and the text rows
	said  []string
	parts [][]string
	wrapW int
	text  []string
	rows  []string
	// shot is the last drawing, and side has the window's rows laid beside the scrollbar at the last paint
	shot  pageShot
	side  render.Scrolled
	turns *wheel.Wheel
}

// PageChange is a change to a page's content, run on the UI loop by its addressee page, so only that page draws again.
type PageChange struct {
	Page   *Page
	Change func() tea.Cmd
}

func (c PageChange) Addressee() wm.Card { return c.Page }

// Window manager interfaces the page answers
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

// Builds a page from the spec, at its end when it follows its last line
func NewPage(env *Env, spec PageSpec) *Page {
	return &Page{env: env, spec: spec, pinned: spec.Follow}
}

func (p *Page) Title() string    { return p.spec.Title }
func (p *Page) Key() string      { return p.spec.Key }
func (p *Page) Selectable() bool { return true }

// Retitle renames the page, which its hub then uses in its trail, after the page's content was narrowed or widened.
func (p *Page) Retitle(title string) { p.spec.Title = title }

func (p *Page) Init() tea.Cmd {
	if p.spec.Init != nil {
		return p.spec.Init(p)
	}
	return nil
}

// Closed runs when the hub says that the page left it.
func (p *Page) Closed() tea.Cmd {
	if p.spec.Closed != nil {
		return p.spec.Closed(p)
	}
	return nil
}

// Confirm asks a question along the bottom, like a list's question, and its act runs yes.
func (p *Page) Confirm(q Question, yes func() tea.Cmd) { p.ask = &question{Question: q, yes: yes} }

// host marks the page as on a hub, which shows the page's question in the hub's foot, and the page draws again without its own foot.
func (p *Page) host() {
	if !p.hosted {
		p.hosted, p.shot.ok = true, false
	}
}

// prompting reports whether the page asks a question, which shows in its foot.
func (p *Page) prompting() bool { return p.ask != nil }

// prompted returns the question while one is up, wrapped so it reads in full and set at the text column.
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

// Count of lines out of view above and below
func (p *Page) Status() string {
	above, below := p.top, p.n-p.top-p.h
	if p.h <= 0 || (above <= 0 && below <= 0) {
		return ""
	}
	return wm.HiddenText(above, max(below, 0))
}

// End moves the view to the page's end.
func (p *Page) End() { p.pinned = true }

// Dropped says that rows left the top of the spec's lines since the last paint, such as output dropped past a limit. A page that does not
// follow its end moves its view up by those rows, so the visible lines stay visible.
func (p *Page) Dropped(rows int) { p.lost += rows }

// Animate draws the page again when its motion's frame changed.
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

// Keeps the frames coming while something on the page moves
func (p *Page) Awake() bool {
	if p.spec.Frame == nil {
		return false
	}
	_, moving := p.spec.Frame()
	return moving
}

// gutter returns the page's scrollbar, capped with the paging keys and lit where the pointer is on it.
func (p *Page) gutter() Scrollbar {
	return p.grip.On(Scrollbar{Height: p.h, Total: p.n, Offset: p.top, Visible: p.h, Up: p.env.Keys.First("list.page.up"),
		Down: p.env.Keys.First("list.page.down")})
}

// onBar reports whether the cell lies on the scrollbar's rail while the lines run past the rows. The rows that a tall question covers are
// off the bar, and so is every row while a question is up.
func (p *Page) onBar(x, y int) bool {
	return p.bar && p.ask == nil && x >= p.w-space.Rail && y >= 0 && y < min(p.h, p.sight)
}

// Grabs reports whether a press at the cell grabs the scrollbar's thumb.
func (p *Page) Grabs(x, y int) bool { return p.onBar(x, y) && p.gutter().OnTrack(y) }

// Hover lights the part of the scrollbar under the pointer and reports whether the lit part changed.
func (p *Page) Hover(x, y int) bool { return p.grip.Hover(p.gutter(), y, p.onBar(x, y)) }

// Wheels reports whether a wheel turn at the cell scrolls the page's lines, which it does on every row in sight while they run past them.
func (p *Page) Wheels(x, y int) bool { return p.bar && y >= 0 && y < min(p.h, p.sight) }

// Moves the view to the line, the page held there unless it is the end of a page that follows its last line
func (p *Page) moveTo(top int) {
	last := max(p.n-p.h, 0)
	p.top = min(max(top, 0), last)
	p.pinned = p.spec.Follow && p.top == last
}

// click pages for a click on a scrollbar cap and grabs the thumb for a click on its track. The rows that a tall question covers ignore
// clicks.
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

// Whether the message only scrolls the page, which changes nothing any card reads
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

// Moves the view for a list movement action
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

// pageLeast is the narrowest width a page asks its spec's lines for, so a spec that lays its lines out by subtracting from the width never
// gets a width too small to subtract from. The page wraps every line that comes out wider than its text width again, so every line shows
// in full.
const pageLeast = 8

// wrapped returns the page's lines wrapped to the text width at width w. The spec's lines are read again only when they may have changed,
// and each line is wrapped again only when it reads differently or the width changed. Lines that come wrapped stay as they are while they
// fit the text width, and only a line wider than that wraps again.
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
	// Lines that read as they did at the last read at this width make the rows they made then. A fitted spec's line stays as it is while it
	// fits the text width, and a wider line wraps, so no line runs past the text column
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

// pictured returns the page's picture rows at the width, in the rows that the lines and the gap under the picture leave on the page at the
// last paint, and four rows at least. The picture is a block like any other, so a gap sets it apart from the lines under it. It returns
// nothing without a picture, and nothing in the plain style, because that style never draws pictures.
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

// Rows returns the page's row count: the rows at the last paint, and before the first paint the wrapped line count at width w, with the
// rows that a standalone page keeps for its foot.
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

// View returns the visible rows set at the text column, beside a scrollbar while the lines run past the rows, and the foot along the
// bottom. A page standing alone keeps its foot's rows whether or not a question is up: a gap and one row of text (footRows). It lays its
// lines out above them, so a question never moves a line: a question longer than the kept rows covers the last rows while it is up. A page
// on a hub leaves its foot to the hub. It draws again only when the visible rows, the position, the size, the question, the scrollbar's lit
// part or the theme changed, and it fits each row again only when the row reads differently.
func (p *Page) View(w, h int) string {
	if narrow(w) {
		// A pane too narrow for text forgets the last paint's rows and scrollbar, so no click, grab or wheel turn lands on a row that is not
		// drawn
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
		// The foot keeps a gap and one row of text, and the lines are laid out above them. A question shows there, and covers the last rows
		// when it needs more, without laying the lines out again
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
