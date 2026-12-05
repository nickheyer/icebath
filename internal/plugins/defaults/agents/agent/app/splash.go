package app

import (
	"image/color"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/app"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/anim"
	"github.com/nickheyer/icebath/v2/pkg/ui/brand"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/mosaic"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// How the splash comes into view: its rows rise from the foot of the banner up, a band of them at a time, each row drawn once as it is
// at rest. The window is drawn again only as a band comes, a handful of times however long the rise takes, and every cell of the banner is
// written to the terminal once, which is all a picture of as many colors as it has cells may cost
const riseBands = 8

// How long the size a banner is wanted at has to hold before the banner is drawn, so a window on its way to a size, opening or dragged,
// draws none for the sizes it passes through
const settle = 60 * time.Millisecond

// The rise settles in about half a second without overshoot
var riseSpring = anim.Spring{Frequency: 10, Damping: 1}

// What a backdrop is drawn for: the cells across and the rows its window has for it, the look whose surface it stands on, and the
// pictures of the backdrop as they were last put
type bannerFor struct {
	w, room int
	look    theme.ID
	serial  uint64
}

// What the rows of the splash at rest were drawn for: the cells drawn, by the first row of them, the window's width and the look
type restFor struct {
	cells *[]mosaic.Cell
	width int
	look  theme.ID
}

// splash is a new window's splash screen while its profile shows it: Theme's backdrop, with the backdrop's art in the window's bottom
// right corner and its logo on the art. The default is the icebath banner: the bather in the tub, drawn in cells from the art, with the
// wordmark over the tub's left end. A logo without art sits in the window's middle (icebath's logo is its name in text), and a backdrop
// with neither shows nothing. The splash rises into view once for each new session opened in the window.
type splash struct {
	// Whether the profile of the window shows it, read as the window opens and as the setting changes
	on bool
	// How far it has risen, from 0 to 1, and the bands of its rows that show, of riseBands
	rise  anim.Value
	bands int
	// Whether it rises now, and whether the last drawing of the window had it
	playing, drawn bool
	// The epoch of the window it rose for, from 1, 0 before it ever did
	played int
	// The backdrop last drawn, none for one that holds no picture, whether it goes into the corner of the window rather than its middle,
	// whether the name stands alone where it holds no picture, and what it was drawn for. The backdrop asked for last, and the count
	// of the askings, by which a backdrop being drawn off the UI loop knows that another was asked for since
	banner [][]mosaic.Cell
	corner bool
	alone  bool
	held   bannerFor
	asked  bannerFor
	asking atomic.Uint64
	// Whether the art could not be read, the name alone standing in for the banner from then on
	broken bool
	// The name alone as cells, for the look it was last made in
	name    [][]mosaic.Cell
	nameFor theme.ID
	// The banner art the style worn writes in text, wide and stacked, as cells, for the look they were made in
	logo, hero [][]mosaic.Cell
	artFor     theme.ID
	// The rows at rest, each drawn the first time it shows, for what they were drawn for
	rest    []string
	restFor restFor
}

// Rows of the splash in a window that many cells across with that many rows for it, and whether they go into the bottom right corner
// rather than the middle. None while there is nothing to show, as before the banner is drawn or in a window too small for the name
func (s *splash) rows(c *chat, t theme.Theme, w, room int) ([]string, bool) {
	if t.Plain {
		// A look with no colors draws no pictures: it writes the name where the logo is icebath's own
		line := plainName(t)
		if across := ansi.StringWidth(line); room > 0 && across <= w && brand.Mark(w, room) {
			return []string{strings.Repeat(" ", (w-across)/2) + line}, false
		}
		return nil, false
	}
	// A style with banner art of its own draws it in place of icebath's backdrop, in the middle of the window
	if art := s.styled(t, w, room); art != nil {
		return s.draw(t, art, w, (w-len(art[0]))/2, false), false
	}
	cells, corner, pictured := s.picture(c, t, w, room)
	if len(cells) == 0 {
		return nil, false
	}
	left := w - len(cells[0])
	if !corner {
		left /= 2
	}
	if !pictured {
		return s.draw(t, cells, w, left, false), false
	}
	// The rise is the picture's, begun as it first shows: a window on its way to its size may show the name alone, which is drawn at
	// rest, so the rise is not spent before the picture is there
	s.show(c.epoch)
	return s.draw(t, cells, w, left, s.playing), corner
}

// The banner art the style worn writes in text that a window that many cells across with that many rows for it holds: the wide art,
// otherwise the stacked art. None where the style has none, neither fits, or the logo of the window's size is a picture a person put in its
// place
func (s *splash) styled(t theme.Theme, w, room int) [][]mosaic.Cell {
	if t.Brand.Logo == "" && t.Brand.Hero == "" || !brand.Mark(w, room) {
		return nil
	}
	if s.artFor != t.ID() {
		s.logo, s.hero, s.artFor = brand.Text(t.Brand.Logo, t), brand.Text(t.Brand.Hero, t), t.ID()
	}
	for _, art := range [][][]mosaic.Cell{s.logo, s.hero} {
		if len(art) > 0 && len(art) <= room && len(art[0]) <= w {
			return art
		}
	}
	return nil
}

// The name in the colors of a look without any of its own to mix: its letters in the color of text and its stroke in red, as the wordmark
// has it
func plainName(t theme.Theme) string {
	ice, bath, _ := strings.Cut(brand.Name, brand.Stroke)
	letters := lipgloss.NewStyle().Foreground(t.Text)
	return letters.Render(ice) + lipgloss.NewStyle().Foreground(t.Alarm).Render(t.Glyphs.Sep) + letters.Render(bath)
}

// Cells the splash draws in a window that many cells across with that many rows for it, whether they go into the bottom right corner of
// the window rather than its middle, and whether they are a picture: the backdrop as large as the window holds it, or the name alone
// where the backdrop is that.
// A backdrop drawn before is taken as it is kept. One no window has had is drawn off the UI loop once the window has held its size for
// a moment, the backdrop drawn before standing in for it while it still fits and is of the same pictures. One whose size the window
// left meanwhile is dropped where it was drawn, so nothing reaches the UI loop for it and no card is drawn again
func (s *splash) picture(c *chat, t theme.Theme, w, room int) (cells [][]mosaic.Cell, corner, pictured bool) {
	name := func() ([][]mosaic.Cell, bool, bool) {
		if room < 1 || w < len([]rune(brand.Name)) {
			return nil, false, false
		}
		return s.named(t), false, false
	}
	if s.broken {
		return name()
	}
	want := bannerFor{w: w, room: room, look: t.ID(), serial: brand.Serial()}
	if s.held != want {
		if back, ok := brand.Drawn(w, room, t.Surface); ok {
			s.banner, s.corner, s.alone, s.held, s.asked = back.Cells, back.Corner, back.Named, want, want
			s.asking.Add(1)
		}
	}
	switch {
	case s.held == want && s.banner != nil:
		return s.banner, s.corner, true
	case s.held == want && s.alone:
		return name()
	case s.held == want:
		return nil, false, false
	}
	if s.asked != want {
		s.asked = want
		turn := s.asking.Add(1)
		kit, surface := c.kit, t.Surface
		go func() {
			time.Sleep(settle)
			if s.asking.Load() != turn {
				return
			}
			back, err := brand.Draw(want.w, want.room, surface)
			if s.asking.Load() != turn {
				return
			}
			kit.ApplyTo(c, func() tea.Cmd {
				switch {
				case s.asked != want:
				case err != nil:
					log.Warn().Err(err).Msg("The new session backdrop could not be drawn, so new sessions only show the name")
					s.broken = true
				default:
					s.banner, s.corner, s.alone, s.held = back.Cells, back.Corner, back.Named, want
				}
				return nil
			})
		}()
	}
	if s.banner != nil && s.held.look == want.look && s.held.serial == want.serial && len(s.banner[0]) <= w && len(s.banner) <= room {
		return s.banner, s.corner, true
	}
	return nil, false, false
}

// The name alone as a row of cells in the inks the surface of the look takes
func (s *splash) named(t theme.Theme) [][]mosaic.Cell {
	if s.name != nil && s.nameFor == t.ID() {
		return s.name
	}
	letters, stroke := brand.Inks(t.Surface)
	var row []mosaic.Cell
	for _, r := range brand.Name {
		cell := mosaic.Cell{Glyph: string(r)}
		switch cell.Glyph {
		case " ":
		case brand.Stroke:
			cell.Fg = stroke
		default:
			cell.Fg = letters
		}
		row = append(row, cell)
	}
	s.name, s.nameFor = [][]mosaic.Cell{row}, t.ID()
	return s.name
}

// Lets go of what the splash drew once the window shows a transcript in its place, a banner being drawn for it dropped as it comes
func (s *splash) leave() {
	if s.banner == nil && s.name == nil && s.asked == (bannerFor{}) {
		return
	}
	s.banner, s.name, s.rest, s.restFor, s.held, s.asked = nil, nil, nil, restFor{}, bannerFor{}, bannerFor{}
	s.asking.Add(1)
}

// Starts the splash rising for the session of the epoch, unless it rose for it already, and marks it drawn
func (s *splash) show(epoch int) {
	s.drawn = true
	if s.played == epoch+1 {
		return
	}
	s.played = epoch + 1
	s.rise = anim.NewValueWith(0, riseSpring)
	s.rise.Set(1)
	s.bands, s.playing = 0, true
}

// step advances the rise by dt seconds and reports whether a different band of rows shows than at the last draw. dt is zero when the
// splash shows immediately in its final position. The window is redrawn only when the band changes, a handful of times for the full rise.
// The rise stops when the splash is no longer drawn, so a filled window does not cost any frames.
func (s *splash) step(dt float64) bool {
	if !s.playing {
		return false
	}
	if !s.drawn {
		s.playing = false
		return false
	}
	bands := riseBands
	if dt != 0 && s.rise.StepLevels(dt, riseBands) {
		bands = int(math.Round(min(max(s.rise.Pos, 0), 1) * riseBands))
	} else {
		s.playing = false
	}
	changed := bands != s.bands
	s.bands = bands
	return changed
}

// Whether the row of that many shows yet, the rows coming a band at a time from the last one up. Every row once the splash rests
func (s *splash) risen(row, rows int) bool {
	return !s.playing || (rows-1-row)*riseBands/rows < s.bands
}

// Rows of the cells as the splash is now, that many cells in from the left of a window that many across: while they rise, a row that has
// not risen yet is left empty, and a row that shows is drawn once and kept until the cells, the width or the look change
func (s *splash) draw(t theme.Theme, cells [][]mosaic.Cell, w, left int, rising bool) []string {
	if now := (restFor{cells: &cells[0], width: w, look: t.ID()}); now != s.restFor || len(s.rest) != len(cells) {
		s.rest, s.restFor = make([]string, len(cells)), now
	}
	pad := strings.Repeat(" ", left)
	out := make([]string, len(cells))
	for row, line := range cells {
		if rising && !s.risen(row, len(cells)) {
			continue
		}
		if s.rest[row] == "" {
			s.rest[row] = pad + inked(line)
		}
		out[row] = s.rest[row]
	}
	return out
}

// A row of cells as text. The colors are written where they change and no oftener, and a cell that holds nothing is left to the window
func inked(cells []mosaic.Cell) string {
	var b strings.Builder
	b.Grow(len(cells) * 12)
	var fg, bg color.RGBA
	for _, cell := range cells {
		if cell.Fg != fg || cell.Bg != bg {
			colors(&b, fg, bg, cell.Fg, cell.Bg)
			fg, bg = cell.Fg, cell.Bg
		}
		b.WriteString(cell.Glyph)
	}
	if fg.A != 0 || bg.A != 0 {
		b.WriteString("\x1b[m")
	}
	return b.String()
}

// Writes what changes the colors in force to the next ones, a color that is none going back to the window's own
func colors(b *strings.Builder, fg, bg, nextFg, nextBg color.RGBA) {
	if nextFg.A == 0 && nextBg.A == 0 {
		b.WriteString("\x1b[m")
		return
	}
	b.WriteString("\x1b[")
	sep := ""
	set := func(none, some string, c color.RGBA) {
		b.WriteString(sep)
		sep = ";"
		if c.A == 0 {
			b.WriteString(none)
			return
		}
		b.WriteString(some)
		for _, v := range [3]uint8{c.R, c.G, c.B} {
			b.WriteByte(';')
			b.WriteString(strconv.Itoa(int(v)))
		}
	}
	if nextFg != fg {
		set("39", "38;2", nextFg)
	}
	if nextBg != bg {
		set("49", "48;2", nextBg)
	}
	b.WriteByte('m')
}

// Raises the splash while it shows, turns the spinners of what the window waits on, goes on laying out the parts of the transcript still to
// come and draws a stream drawn behind what came once its wait is over, while the window is on the space in view, and pulses the send button
// while a reply runs, answering whether any of them drew anything new
func (c *chat) Animate(dt float64) bool {
	moved := c.intro.step(dt)
	if len(c.errands) > 0 {
		if frame := cards.SpinFrame(c.errands[0].since); frame != c.spun {
			c.spun, moved = frame, true
		}
	}
	due := !c.dueAt.IsZero() && !time.Now().Before(c.dueAt)
	if (c.laying() || due) && c.kit.WM.WorkspaceOf(c) == c.kit.WM.Active() {
		moved = true
	}
	// What shows around the window in view turns with its frames
	if c.desk.front == c && c.desk.around.Animate(dt) {
		moved = true
	}
	return c.composer.Animate(dt) || moved
}

// Keeps the frames coming while the splash rises, which draws the window again only as a band of its rows comes, the send button
// pulses, a spinner of what the window waits on turns, parts of the transcript are still to be laid out, a stream drawn behind what came
// waits to be drawn again or something that shows around the window in view turns
func (c *chat) Awake() bool {
	return c.intro.playing || c.composer.Awake() || len(c.errands) > 0 || c.laying() || !c.dueAt.IsZero() ||
		c.desk.front == c && c.desk.around.Awake()
}

// welcome returns an empty window's rows, w columns wide: the reason the agent can't answer yet, from the top, at space.Lead and wrapped
// short of the scrollbar's rail, when it can't answer, and for a new window with a profile that shows the splash, the splash in the room
// under that, a gap apart: the banner in the window's bottom right corner, or just the name in the middle.
func (c *chat) welcome(w int) []row {
	t := c.kit.Env.Theme
	var rows []row
	if c.stranded != "" {
		for _, line := range atLead("", c.stranded, lineWidth(w), func(text string) string { return render.Dim(text, t) }) {
			rows = append(rows, row{text: line})
		}
	}
	if !c.intro.on || c.id != "" || c.starting || len(c.waiting) > 0 {
		c.intro.leave()
		return rows
	}
	// A row stays clear between why the agent can't answer and the splash
	between := 0
	if len(rows) > 0 {
		between = space.Gap
	}
	room := c.shown - len(rows) - between
	lines, corner := c.intro.rows(c, t, w, room)
	if len(lines) == 0 {
		return rows
	}
	// The welcome of the style worn over the splash, a row clear between them, in the middle of the window where the room holds both
	if greet := t.Brand.Welcome; greet != "" && ansi.StringWidth(greet) <= w && len(lines)+1+space.Gap <= room {
		centered := strings.Repeat(" ", (w-ansi.StringWidth(greet))/2) + render.Dim(greet, t)
		lines = append(append([]string{centered}, make([]string, space.Gap)...), lines...)
	}
	above := room - len(lines)
	if !corner {
		above /= 2
	}
	rows = append(rows, make([]row, between+above)...)
	for _, line := range lines {
		rows = append(rows, row{text: line})
	}
	return rows
}

// readSplash reads off the UI loop whether the window's profile shows the splash.
// An unreadable value shows no splash. Only this window is drawn again, and only when the answer changed.
func (c *chat) readSplash() tea.Cmd {
	on := c.on()
	c.asked.splash++
	turn := c.asked.splash
	return tui.Reread(c, func() func() bool {
		shown := false
		if value, err := app.Used(c.kit.Env.Ctx, c.desk.settings, agentconfig.Splash, on); err == nil {
			shown = app.On(value)
		}
		return func() bool {
			// A read of a profile the window moved off since answers for none it shows
			if turn != c.asked.splash || c.on() != on || c.intro.on == shown {
				return false
			}
			c.intro.on = shown
			return true
		}
	})
}
