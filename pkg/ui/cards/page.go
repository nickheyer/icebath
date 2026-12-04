package cards

import (
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Page a caller describes: lines read again only once they may have changed, keys of its own and whether it follows its last line
type PageSpec struct {
	Title, Key string
	// Picture drawn above the lines, as large as the page's width and the rows the lines leave it allow, as the kit draws every picture;
	// nil for none
	Picture *gfx.Picture
	// Lines at the width given, styled by the caller. They are read again only once something may have changed them: a card took a
	// message other than the page's own scrolling, the frame of its motion moved on, the width changed, or a second went by for lines that
	// follow the clock. Lines that read as they did before, such as the very slice returned again, are neither wrapped nor fitted again,
	// so a long page costs only the lines that changed
	Lines func(w int) []string
	// Keymap context of the page's own actions and those actions by id
	Context string
	Actions map[string]func(p *Page) tea.Cmd
	// Buttons for the page's own actions
	Hints func(p *Page) []wm.Hint
	// Keeps the last line in view while the page sits at its end, for output that grows
	Follow bool
	// Lines come wrapped to the width they are read at, one row each, so the page shows them as they are: for long output that keeps
	// its own wrapped lines rather than have them wrapped again on every view
	Fitted bool
	// Frame of what moves on the page, such as a spinner, and whether it still moves: the page draws again each time the frame changes
	Frame func() (frame int, moving bool)
	// Runs when the page first shows
	Init func(p *Page) tea.Cmd
	// Runs when the page leaves the hub it was shown in, or the hub closes, to stop what the page started
	Closed func(p *Page) tea.Cmd
}

// The rows in view of a page as last drawn and what they were drawn for, kept while all of it stays the same. The question as last
// wrapped. And each row in view as last fitted, for the width and theme it was fitted in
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

// Card of text lines scrolled with the list keys, such as help, a sign in in progress or the output of a command
type Page struct {
	env  *Env
	spec PageSpec
	top  int
	// Whether the page sits at its last line, kept there while it grows
	pinned bool
	n, h   int
	// Width of the last paint, and whether it spent its last columns on the scrollbar
	w   int
	bar bool
	// One past the row of the thumb held through a drag, zero between drags
	held int
	// Frame of its motion last drawn
	frame int
	// Question asked along the bottom, the keys answering it until it is answered
	ask *question
	// Whether the lines were read, the count of changes, the width, the height and the frame they were last read at, and when
	loaded    bool
	read      uint64
	readW     int
	readH     int
	readFrame int
	readAt    time.Time
	// Lines as last read and what each wrapped to at the width it was wrapped at, the rows they make, and every row with the picture's
	said  []string
	parts [][]string
	wrapW int
	text  []string
	rows  []string
	// What was last drawn, and the rows of the window as last laid beside the scrollbar
	shot pageShot
	side render.Scrolled
}

// Change of what a page shows, run on the UI loop by the page it is addressed to so that page alone draws again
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

// Names the page again, as its hub then names it in its trail, once what it shows was narrowed or widened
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

// Asks a question along the bottom, its act running yes, as a list asks its own
func (p *Page) Confirm(q Question, yes func() tea.Cmd) { p.ask = &question{Question: q, yes: yes} }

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

// Draws the page again when the frame of its motion changed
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

// Scrollbar of the page capped with the keys that page it
func (p *Page) gutter() Scrollbar {
	return Scrollbar{Height: p.h, Total: p.n, Offset: p.top, Visible: p.h, Up: p.env.Keys.First("list.page.up"), Down: p.env.Keys.First("list.page.down")}
}

// Reports whether a press at the cell takes hold of the thumb of the scrollbar
func (p *Page) Grabs(x, y int) bool {
	return p.bar && p.ask == nil && x >= p.w-2 && p.gutter().OnTrack(y)
}

// Moves the view to the line, the page held there unless it is the end of a page that follows its last line
func (p *Page) moveTo(top int) {
	last := max(p.n-p.h, 0)
	p.top = min(max(top, 0), last)
	p.pinned = p.spec.Follow && p.top == last
}

// Pages for a click on a cap of the scrollbar and takes hold of the thumb for one on its track
func (p *Page) click(x, y int) {
	if !p.bar || x < p.w-2 || y < 0 || y >= p.h {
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

// Columns of the text of the page at the width, short of the scrollbar when the page is wide enough for one
func (p *Page) inner(w int) int {
	if w >= ScrollbarWidth {
		return w - 2
	}
	return w
}

// Lines of the page wrapped to the width: the lines of the spec read again only once they may have changed, and each wrapped again only
// once it reads differently or the width changed
func (p *Page) wrapped(w int) []string {
	if p.spec.Lines == nil && p.spec.Picture == nil {
		return nil
	}
	if p.loaded && p.read == news.Load() && p.readW == w && p.readH == p.h && p.readFrame == p.frame && time.Since(p.readAt) < time.Second {
		return p.rows
	}
	p.loaded, p.read, p.readW, p.readH, p.readFrame, p.readAt = true, news.Load(), w, p.h, p.frame, time.Now()
	width := max(w-2, 8)
	var said []string
	if p.spec.Lines != nil {
		said = p.spec.Lines(width)
	}
	picture := p.pictured(width, len(said))
	if p.spec.Fitted {
		// Kept as read, so lines the spec changes in place later are told from these, written over the rows of the last read so a long
		// output read again every frame of its spinner makes nothing new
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

// Rows of the page's picture at the width, in the rows the lines leave it of the page as last drawn, four at the least. None without one
// or in the plain style, which draws none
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

// Rows the page fills: those it painted last, and before its first paint those its lines wrap to at the width
func (p *Page) Rows(w int) int {
	if p.h > 0 {
		return p.n
	}
	return len(p.wrapped(p.inner(w)))
}

// The rows in view fitted to the width beside the scrollbar, the question along the bottom: drawn again only once the rows in view, the
// place, the size, the question or the theme changed, each row fitted again only when it reads differently
func (p *Page) View(w, h int) string {
	t := p.env.Theme
	look := lookOf(t)
	inner := p.inner(w)
	lines := p.wrapped(inner)
	s := &p.shot
	full := h
	// The question takes the last rows, wrapped so it is read whole
	var foot []string
	if p.ask != nil {
		if !s.footOK || s.footAsk != p.ask || s.footW != w || s.footLook != look {
			s.foot, s.footAsk, s.footW, s.footLook, s.footOK = p.ask.lines(w, t), p.ask, w, look, true
		}
		foot = s.foot[:min(len(s.foot), max(h-1, 1))]
		h = max(h-len(foot), 0)
	}
	p.n, p.h, p.w, p.bar = len(lines), h, w, inner < w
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
	if !s.fitOK || s.fitW != inner || s.fitLook != look {
		s.fits = nil
	}
	fits := make(map[string]string, h)
	out := make([]string, 0, h)
	for _, line := range shown {
		fitted, ok := s.fits[line]
		if !ok {
			fitted = render.Fit(" "+line, inner, t)
		}
		fits[line] = fitted
		out = append(out, fitted)
	}
	s.fits, s.fitW, s.fitLook, s.fitOK = fits, inner, look, true
	for len(out) < h {
		out = append(out, "")
	}
	if p.bar && h > 0 {
		out = p.side.Lay(g, out, w, t)
	}
	view := strings.Join(append(slices.Clip(out), foot...), "\n")
	s.ok, s.w, s.h, s.n, s.top, s.ask, s.look, s.up, s.down = true, w, full, p.n, p.top, p.ask, look, g.Up, g.Down
	s.window, s.view = slices.Clone(shown), view
	return view
}
