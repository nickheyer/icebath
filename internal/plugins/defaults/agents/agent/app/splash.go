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

// Number of bands the splash rises in. Its rows rise from the banner bottom up, one band at a time, and each row is drawn once in its final
// form. The window redraws only when a band arrives, a handful of times regardless of how long the rise takes, and each banner cell goes to
// the terminal once, which is the minimum cost for a picture with a different color in every cell
const riseBands = 8

// Delay before the banner is drawn, during which the requested banner size must stay unchanged. A window that is opening or being dragged to
// a size skips the banner for the sizes it passes through
const settle = 60 * time.Millisecond

// The rise settles in about half a second without overshoot
var riseSpring = anim.Spring{Frequency: 10, Damping: 1}

// Inputs for a backdrop drawing: the window width in cells, the rows available for the backdrop, the look that supplies its surface, and the
// serial that changes whenever the backdrop pictures change
type bannerFor struct {
	w, room int
	look    theme.ID
	serial  uint64
}

// Inputs for the cached splash rows in their final form: the drawn cells, identified by their first row, the window width and the look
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
	// Whether the window profile shows the splash, read when the window opens and when the setting changes
	on bool
	// How far the splash has risen, from 0 to 1, and how many row bands show, out of riseBands
	rise  anim.Value
	bands int
	// Whether the splash is rising, and whether the last window drawing included it
	playing, drawn bool
	// Window epoch plus one for the last rise, or zero before the first rise
	played int
	// The last drawn backdrop, or nil when the backdrop has no picture. corner reports whether it goes into the window corner rather than the
	// middle, alone reports whether only the name shows because the backdrop has no picture, and held records the drawing inputs. asked
	// records the last requested backdrop, and asking counts the requests, so a backdrop drawing off the UI loop can detect that a newer
	// request replaced it
	banner [][]mosaic.Cell
	corner bool
	alone  bool
	held   bannerFor
	asked  bannerFor
	asking atomic.Uint64
	// Whether the art could not be read. After that, only the name shows in place of the banner
	broken bool
	// Cells for the bare name, and the look used to make them
	name    [][]mosaic.Cell
	nameFor theme.ID
	// Text banner art from the current style, wide and stacked, as cells, and the look used to make them
	logo, hero [][]mosaic.Cell
	artFor     theme.ID
	// The rows in their final form, each drawn the first time it shows, and the inputs used to draw them
	rest    []string
	restFor restFor
}

// Returns the splash rows for a window w cells wide with room rows free, and whether they go into the bottom right corner rather than the
// middle. It returns nil while there is nothing to show, such as before the banner is drawn or in a window too small for the name
func (s *splash) rows(c *chat, t theme.Theme, w, room int) ([]string, bool) {
	if t.Plain {
		// A look without colors cannot draw pictures, so it writes the name when the logo is the icebath logo
		line := plainName(t)
		if across := ansi.StringWidth(line); room > 0 && across <= w && brand.Mark(w, room) {
			return []string{strings.Repeat(" ", (w-across)/2) + line}, false
		}
		return nil, false
	}
	// A style with its own banner art draws that art in place of the icebath backdrop, in the middle of the window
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
	// The rise belongs to the picture and starts when the picture first shows. A window that is still reaching its size may show only the
	// name, which is drawn in its final form, so the rise is not spent before the picture arrives
	s.show(c.epoch)
	return s.draw(t, cells, w, left, s.playing), corner
}

// Returns the current style's text banner art that fits a window w cells wide with room rows free: the wide art, otherwise the stacked art.
// It returns nil when the style has no banner art, neither art fits, or the logo for the window size is a picture that the user set in its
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

// Returns the name for a look without colors to mix: the letters in the text color and the stroke in the alarm color, like the red stroke
// in the wordmark
func plainName(t theme.Theme) string {
	ice, bath, _ := strings.Cut(brand.Name, brand.Stroke)
	letters := lipgloss.NewStyle().Foreground(t.Text)
	return letters.Render(ice) + lipgloss.NewStyle().Foreground(t.Alarm).Render(t.Glyphs.Sep) + letters.Render(bath)
}

// Returns the cells the splash draws in a window w cells wide with room rows free, whether they go into the bottom right corner rather
// than the middle, and whether they are a picture. The picture is the backdrop at the biggest size that fits the window, and the cells show
// only the name when the backdrop is the name.
// A backdrop drawn before comes from the brand cache unchanged. A new backdrop size is drawn off the UI loop once the window keeps its size
// for a moment, and the previous backdrop fills in while it still fits and uses the same pictures. When the window leaves a size before its
// backdrop is ready, the drawing goroutine drops that backdrop, so nothing reaches the UI loop and no card is drawn again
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

// Returns only the name as a row of cells, in the inks for the look surface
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

// Releases what the splash drew once the window shows a transcript in its place, and drops any banner still being drawn when it arrives
func (s *splash) leave() {
	if s.banner == nil && s.name == nil && s.asked == (bannerFor{}) {
		return
	}
	s.banner, s.name, s.rest, s.restFor, s.held, s.asked = nil, nil, nil, restFor{}, bannerFor{}, bannerFor{}
	s.asking.Add(1)
}

// Starts the splash rise for the epoch session unless it already rose for that session, and marks the splash drawn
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

// Whether a row shows at this point in the rise, given the row count. Rows arrive a band at a time from the last row up, and every row
// shows once the splash rests
func (s *splash) risen(row, rows int) bool {
	return !s.playing || (rows-1-row)*riseBands/rows < s.bands
}

// Returns the splash rows for the cells, left cells in from the left edge of a window w cells wide. During the rise, a row that has not
// risen is left empty. A row that shows is drawn once and kept until the cells, the width or the look change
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

// Returns a row of cells as text. The colors are written only where they change, and a cell without colors keeps the window default colors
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

// Writes the escape sequence that changes the active colors to the next colors. A missing color goes back to the window default color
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

// Raises the splash while it shows, turns the spinners for pending window errands, and keeps laying out the transcript parts still to come.
// While the window is on the active workspace, it also redraws a stream that lags behind its text once the wait for that stream is over. It
// animates the plugin views around the front window, pulses the send button while a reply runs, and reports whether any of them drew
// anything new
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
	// The plugin views around the front window turn with its frames
	if c.desk.front == c && c.desk.around.Animate(dt) {
		moved = true
	}
	return c.composer.Animate(dt) || moved
}

// Keeps the frames coming while the splash rises, which redraws the window only when a band of rows arrives, while the send button pulses,
// while a spinner for a pending errand turns, while transcript parts wait to be laid out, while a stream that lags behind its text waits to
// be drawn again, or while a plugin view around the front window turns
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
	// The current style's welcome line goes above the splash with a clear row between them, centered, when the room fits both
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
// An unreadable value hides the splash. Only this window is drawn again, and only when the answer changed.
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
			// A stale read, a read for a profile that the window has left, or an unchanged answer leaves the window unchanged
			if turn != c.asked.splash || c.on() != on || c.intro.on == shown {
				return false
			}
			c.intro.on = shown
			return true
		}
	})
}
