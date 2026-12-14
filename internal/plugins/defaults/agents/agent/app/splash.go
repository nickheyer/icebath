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
	"github.com/nickheyer/icebath/v2/pkg/pictures/mosaic"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/anim"
	"github.com/nickheyer/icebath/v2/pkg/ui/brand"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// riseBands is the number of horizontal bands rendered from bottom to top during the splash rise animation.
const riseBands = 8

// settle debounces backdrop rendering while the window size is changing.
const settle = 60 * time.Millisecond

// riseSpring settles the splash rise animation in ~0.5s without overshoot.
var riseSpring = anim.Spring{Frequency: 10, Damping: 1}

// bannerFor keys a rendered backdrop image by terminal dimensions, theme ID, and asset serial.
type bannerFor struct {
	w, room int
	look    theme.ID
	serial  uint64
}

// restFor caches finalized splash strings by backing cell slice, width, and theme.
type restFor struct {
	cells *[]mosaic.Cell
	width int
	look  theme.ID
}

// splash manages the opening screen banner and rise animation for a new session window.
type splash struct {
	// Whether the profile enables the splash screen.
	on bool
	// Rise spring position [0..1] and visible bottom band count.
	rise  anim.Value
	bands int
	// Whether the rise animation is active and whether the previous frame rendered the splash.
	playing, drawn bool
	// Epoch+1 of the most recent rise animation, or 0 before the first.
	played int
	// Cached backdrop cell grid, corner placement, name-only flag, and request tracking.
	banner [][]mosaic.Cell
	corner bool
	alone  bool
	held   bannerFor
	asked  bannerFor
	asking atomic.Uint64
	// Set after an art-loading error so subsequent windows show only the text name.
	broken bool
	// Cached mosaic cells for the fallback plain name.
	name    [][]mosaic.Cell
	nameFor theme.ID
	// Cached wide and stacked ASCII brand logos for the active theme.
	logo, hero [][]mosaic.Cell
	artFor     theme.ID
	// Cached final rendered rows for the settled splash.
	rest    []string
	restFor restFor
}

// rows returns rendered splash lines and whether they sit in the bottom-right corner instead of centered, or nil if hidden.
func (s *splash) rows(c *chat, t theme.Theme, w, room int) ([]string, bool) {
	if t.Plain {
		// Plain monochrome themes render the styled name when no mosaic art is available.
		line := plainName(t)
		if across := ansi.StringWidth(line); room > 0 && across <= w && brand.Mark(w, room) {
			return []string{strings.Repeat(" ", (w-across)/2) + line}, false
		}
		return nil, false
	}
	// Custom theme brand art renders centered in place of the default backdrop.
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
	// Start the rise animation only once the picture itself renders.
	s.show(c.epoch)
	return s.draw(t, cells, w, left, s.playing), corner
}

// styled returns the widest fitting theme brand banner art (wide or stacked), or nil if unavailable or overridden by an image.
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

// plainName renders the icebath brand name for monochrome themes using the alarm color for the slash separator.
func plainName(t theme.Theme) string {
	ice, bath, _ := strings.Cut(brand.Name, brand.Stroke)
	letters := lipgloss.NewStyle().Foreground(t.Text)
	return letters.Render(ice) + lipgloss.NewStyle().Foreground(t.Alarm).Render(t.Glyphs.Sep) + letters.Render(bath)
}

// picture returns cached or asynchronously rendered mosaic cells for the splash backdrop, falling back to the text name on errors.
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
			if kit != nil && kit.Env != nil && kit.Env.Ctx != nil {
				select {
				case <-kit.Env.Ctx.Done():
					return
				case <-time.After(settle):
				}
			} else {
				time.Sleep(settle)
			}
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
					log.Warn().Err(err).Msg("Failed to draw session backdrop, falling back to name only")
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

// named returns cached mosaic cells for the fallback brand name in the theme's surface colors.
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

// leave releases splash image caches and cancels in-flight renders once the transcript takes over.
func (s *splash) leave() {
	if s.banner == nil && s.name == nil && s.asked == (bannerFor{}) {
		return
	}
	s.banner, s.name, s.rest, s.restFor, s.held, s.asked = nil, nil, nil, restFor{}, bannerFor{}, bannerFor{}
	s.asking.Add(1)
}

// show starts the rise animation once per chat epoch and marks the splash as drawn.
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

// step advances the rise spring by dt seconds (0 snaps to final state) and reports whether visible bands changed.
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

// risen reports whether row is visible at the current bottom-up rise band.
func (s *splash) risen(row, rows int) bool {
	return !s.playing || (rows-1-row)*riseBands/rows < s.bands
}

// draw formats and caches splash rows with left padding, omitting unrisen rows during animation.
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

// inked encodes a cell row as ANSI text, emitting color escapes only on color changes.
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

// Animate advances window animations (splash rise, errand spinners, deferred stream renders, plugin views, and composer pulse).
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
	// Advance plugin views anchored to the focused chat window.
	if c.desk.front == c && c.desk.around.Animate(dt) {
		moved = true
	}
	return c.composer.Animate(dt) || moved
}

// Awake reports whether the window needs ongoing animation ticks.
func (c *chat) Awake() bool {
	return c.intro.playing || c.composer.Awake() || len(c.errands) > 0 || c.laying() || !c.dueAt.IsZero() ||
		c.desk.front == c && c.desk.around.Awake()
}

// welcome renders an empty window's startup message and splash graphic.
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
	// Leave a blank gap between the stranded notice and the splash.
	between := 0
	if len(rows) > 0 {
		between = space.Gap
	}
	room := c.shown - len(rows) - between
	lines, corner := c.intro.rows(c, t, w, room)
	if len(lines) == 0 {
		return rows
	}
	// Show the theme greeting centered above the splash when both fit.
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

// readSplash asynchronously reads the profile's Splash setting and redraws this window only if it changed.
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
			// Ignore stale reads, profile switches, or unchanged values.
			if turn != c.asked.splash || c.on() != on || c.intro.on == shown {
				return false
			}
			c.intro.on = shown
			return true
		}
	})
}
