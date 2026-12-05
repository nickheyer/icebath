package cards

import (
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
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
	// page costs only the changed lines
	Lines func(w int) []string
	// Context is the keymap context for the page's own actions, and Actions has those actions by id
	Context string
	Actions map[string]func(p *Page) tea.Cmd
	// Hints returns the buttons for the page's own actions
	Hints func(p *Page) []wm.Hint
	// Follow keeps the last line visible while the page sits at its end, for growing output
	Follow bool
	// Fitted says that the lines come wrapped to their reading width, one row each, so the page shows them unchanged. It suits long
	// output that keeps its own wrapped lines instead of wrapping them again on every view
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
	window   []string
	view     string
	foot     []string
	footW    int
	footAsk  *question
	footLook look
	footOK   bool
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
	n, h   int
	// w is the width at the last paint, and bar reports whether the lines ran past the rows then, beside a scrollbar
	w   int
	bar bool
	// held is one past the thumb row held through a drag, and zero between drags
	held int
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
	shot pageShot
	side render.Scrolled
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

// Told by the hub that the page left it
func (p *Page) Closed() tea.Cmd {
	if p.spec.Closed != nil {
		return p.spec.Closed(p)
	}
	return nil
}

// Confirm asks a question along the bottom, like a list's question, and its act runs yes.
func (p *Page) Confirm(q Question, yes func() tea.Cmd) { p.ask = &question{Question: q, yes: yes} }

// host marks the page as on a hub, which shows the page's question in its own foot.
func (p *Page) host() { p.hosted = true }

// prompted returns the question while one is up, wrapped so it reads in full and set at the text column.
func (p *Page) prompted(w int) []string {
	if p.ask == nil {
		return nil
	}
	return p.ask.lines(w, p.env.Theme)
}

// bannered returns an empty banner, because a page never shows one.
func (p *Page) bannered(int) ([]string, int) { return nil, 0 }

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

// Moves the view to its end
func (p *Page) End() { p.pinned = true }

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

// gutter returns the page's scrollbar, capped with the paging keys.
func (p *Page) gutter() Scrollbar {
	return Scrollbar{Height: p.h, Total: p.n, Offset: p.top, Visible: p.h, Up: p.env.Keys.First("list.page.up"), Down: p.env.Keys.First("list.page.down")}
}

// Grabs reports whether a press at the cell grabs the scrollbar's thumb.
func (p *Page) Grabs(x, y int) bool {
	return p.bar && p.ask == nil && x >= p.w-space.Rail && p.gutter().OnTrack(y)
}

// Moves the view to the line, the page held there unless it is the end of a page that follows its last line
func (p *Page) moveTo(top int) {
	last := max(p.n-p.h, 0)
	p.top = min(max(top, 0), last)
	p.pinned = p.spec.Follow && p.top == last
}

// click pages for a click on a scrollbar cap and grabs the thumb for a click on its track.
func (p *Page) click(x, y int) {
	if !p.bar || x < p.w-space.Rail || y < 0 || y >= p.h {
		return
	}
	g := p.gutter()
	switch hit, _ := g.Hit(y); hit {
	case ScrollPageUp:
		p.scroll("list.page.up")
	case ScrollPageDown:
		p.scroll("list.page.down")
	case ScrollJump:
		p.held = g.Grab(y) + 1
		p.moveTo(g.DragTo(y, p.held-1))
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
		if p.held > 0 {
			p.moveTo(p.gutter().DragTo(msg.Y, p.held-1))
		}
	case tea.MouseReleaseMsg:
		p.held = 0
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
		if msg.Button == tea.MouseWheelUp {
			p.scroll("list.up")
		} else {
			p.scroll("list.down")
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

// wrapped returns the page's lines wrapped to the text width at width w. The spec's lines are read again only when they may have changed,
// and each line is wrapped again only when it reads differently or the width changed.
func (p *Page) wrapped(w int) []string {
	if p.spec.Lines == nil && p.spec.Picture == nil {
		return nil
	}
	if p.loaded && p.read == news.Load() && p.readW == w && p.readH == p.h && p.readFrame == p.frame && time.Since(p.readAt) < time.Second {
		return p.rows
	}
	p.loaded, p.read, p.readW, p.readH, p.readFrame, p.readAt = true, news.Load(), w, p.h, p.frame, time.Now()
	width := max(textWidth(w), 8)
	var said []string
	if p.spec.Lines != nil {
		said = p.spec.Lines(width)
	}
	picture := p.pictured(width, len(said))
	if p.spec.Fitted {
		// The rows are kept unchanged, so lines that the spec changes in place later differ from them. They are written over the last read's
		// rows, so a long output read again on every spinner frame allocates nothing
		if rows := slices.Concat(picture, said); !slices.Equal(p.rows, rows) {
			p.rows = append(p.rows[:0], rows...)
		}
		return p.rows
	}
	// Lines that read as they did at the last read at this width make the rows they made then
	if p.wrapW != width || !slices.Equal(said, p.said) {
		parts := make([][]string, len(said))
		text := make([]string, 0, len(said))
		for i, line := range said {
			switch {
			case p.wrapW == width && i < len(p.said) && p.said[i] == line:
				parts[i] = p.parts[i]
			case line == "":
				parts[i] = []string{""}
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

// pictured returns the page's picture rows at the width, in the rows that the lines leave on the page at the last paint, and four rows at
// least. It returns nothing without a picture, and nothing in the plain style, because that style never draws pictures.
func (p *Page) pictured(width, lines int) []string {
	if p.spec.Picture == nil || p.env.Theme.Plain {
		return nil
	}
	room := 20
	if p.h > 0 {
		room = max(p.h-lines, 4)
	}
	rows, _ := p.spec.Picture.Rows(width, room, p.env.Theme.Surface)
	return rows
}

// Rows returns the page's row count: the rows at the last paint, and before the first paint the wrapped line count at width w.
func (p *Page) Rows(w int) int {
	if p.h > 0 {
		return p.n
	}
	return len(p.wrapped(w))
}

// View returns the visible rows set at the text column, beside a scrollbar while the lines run past the rows, and the question along the
// bottom, a gap under them. It draws again only when the visible rows, the position, the size, the question or the theme changed, and it
// fits each row again only when the row reads differently.
func (p *Page) View(w, h int) string {
	t := p.env.Theme
	look := lookOf(t)
	lw := lineWidth(w)
	lines := p.wrapped(w)
	s := &p.shot
	full := h
	// The question takes the last rows, wrapped so it reads in full, unless the page's hub shows it
	var foot []string
	if p.ask != nil && !p.hosted {
		if !s.footOK || s.footAsk != p.ask || s.footW != w || s.footLook != look {
			s.foot, s.footAsk, s.footW, s.footLook, s.footOK = append(gaps(), p.ask.lines(w, t)...), p.ask, w, look, true
		}
		foot = s.foot[:min(len(s.foot), max(h-1, 1))]
		h = max(h-len(foot), 0)
	}
	p.n, p.h, p.w = len(lines), h, w
	p.bar = h > 0 && p.n > h
	last := max(p.n-h, 0)
	if p.pinned {
		p.top = last
	}
	p.top = min(max(p.top, 0), last)
	shown := lines[p.top:min(p.top+h, len(lines))]
	g := p.gutter()
	if s.ok && s.w == w && s.h == full && s.n == p.n && s.top == p.top && s.ask == p.ask && s.look == look && s.up == g.Up && s.down == g.Down &&
		slices.Equal(s.window, shown) {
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
			fitted = render.Fit(leadPad+line, lw, t)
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
	view := strings.Join(append(slices.Clip(out), foot...), "\n")
	s.ok, s.w, s.h, s.n, s.top, s.ask, s.look, s.up, s.down = true, w, full, p.n, p.top, p.ask, look, g.Up, g.Down
	s.window, s.view = slices.Clone(shown), view
	return view
}
