package wm

import (
	"image/color"
	"strconv"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
)

// Adds that many shades, each of a color of its own, to those the cache keeps at the strength
func shade(cache *shadeCache, look uint64, amount float64, from, n int) {
	shades := cache.at(look, amount)
	for i := from; i < from+n; i++ {
		shades[color.RGBA{R: uint8(i >> 16), G: uint8(i >> 8), B: uint8(i), A: 0xff}] = color.Black
		cache.size++
	}
}

func TestShadesOfAScreenOfPicturesAreKeptFromFrameToFrame(t *testing.T) {
	// A wide screen that is all pictures drawn in cells: two colors of its own to every cell
	const colors = 2 * 240 * 67
	var cache shadeCache
	shade(&cache, 1, 0.45, 0, colors)
	if kept := len(cache.at(1, 0.45)); kept != colors {
		t.Errorf("%d of the %d shades of one screen are kept for its next frame", kept, colors)
	}
	if kept := len(cache.at(1, 0.25)); kept != 0 {
		t.Errorf("%d shades made at one strength are handed out at another", kept)
	}
	if kept := len(cache.at(2, 0.45)); kept != 0 {
		t.Errorf("%d shades are kept under another look", kept)
	}
}

func TestShadesStartOverOnceThereAreTooMany(t *testing.T) {
	var cache shadeCache
	shade(&cache, 1, 0.45, 0, maxShades+1)
	if kept := len(cache.at(1, 0.45)); kept != 0 {
		t.Errorf("%d shades are kept past the most that are", kept)
	}
}

// Card that shows a picture drawn in cells over its whole view, every cell in two colors of its own, or a few words when it has none
type canvas struct {
	title   string
	picture bool
}

func (c *canvas) Title() string                  { return c.title }
func (c *canvas) Init() tea.Cmd                  { return nil }
func (c *canvas) Update(tea.Msg) (Card, tea.Cmd) { return c, nil }

func (c *canvas) View(w, h int) string {
	if !c.picture {
		return "a few words"
	}
	var b strings.Builder
	for y := range h {
		if y > 0 {
			b.WriteByte('\n')
		}
		for x := range w {
			b.WriteString("\x1b[38;2;" + strconv.Itoa(40+x) + ";" + strconv.Itoa(60+y) + ";200;48;2;" + strconv.Itoa(90+y) + ";30;" +
				strconv.Itoa(50+x) + "m▀")
		}
		b.WriteString("\x1b[m")
	}
	return b.String()
}

// A window manager with a screen of that size, at rest
func stage(t *testing.T, w, h int) *Model {
	t.Helper()
	m := New()
	m.SetSize(w, h)
	if m.Active() == nil {
		m.AddWorkspace("")
	}
	return m
}

// Steps the frames until nothing moves, drawing each, and counts for every cell that holds a block of a picture at any time how often
// it was written again
func (m *Model) settleCounting(t *testing.T) (written map[[2]int]int, frames int) {
	t.Helper()
	type look struct {
		text   string
		fg, bg color.Color
	}
	seen := map[[2]int]look{}
	written = map[[2]int]int{}
	take := func(first bool) {
		m.owed = true
		m.View()
		for y, line := range m.buf.Lines {
			for x := range line {
				c := &line[x]
				at := [2]int{x, y}
				now := look{text: c.Content, fg: c.Style.Fg, bg: c.Style.Bg}
				was, had := seen[at]
				if had && now != was && (now.text == "▀" || was.text == "▀") && !first {
					written[at]++
				}
				seen[at] = now
			}
		}
	}
	take(true)
	still := 0
	for ; frames < 600 && still < 3; frames++ {
		if m.Advance(1.0 / 60) {
			still = 0
		} else {
			still++
		}
		take(false)
	}
	if still < 3 {
		t.Fatal("the window manager never came to rest")
	}
	return written, frames
}

// How often the cell written most often was written, and how many cells were written at all
func most(written map[[2]int]int) (times, cells int) {
	for _, n := range written {
		times = max(times, n)
	}
	return times, len(written)
}

func TestPictureGoesUnderTheVeilWithEachOfItsCellsWrittenOnce(t *testing.T) {
	m := stage(t, 80, 30)
	m.Open(m.Active(), &canvas{title: "picture", picture: true})
	m.settleCounting(t)
	m.ShowOverlay(&canvas{title: "over"})
	// The overlay stands where it comes to rest from its first frame, so nothing but the fades changes what shows: an edge on its way
	// out over the picture would cover and bare the cells it passes, which is the overlay moving and no fade
	m.placeOverlay()
	m.overlay.rect.Snap()
	written, _ := m.settleCounting(t)
	if _, cells := most(written); cells < 500 {
		t.Fatalf("only %d cells of the picture changed as the veil came, so the picture was not on the stage", cells)
	}
	// Three fades run as an overlay opens: the veil comes over the picture, the picture's card dims as it loses the focus, and the overlay
	// comes in over a part of the picture. Each fade writes a picture cell once at most, where a fade drawn in steps wrote it eight times.
	// Only the first two fades write a picture cell outside the overlay's frame.
	x, y, w, h := m.overlay.rect.Cells()
	y += barHeight
	for at, times := range written {
		under := at[0] >= x && at[0] < x+w && at[1] >= y && at[1] < y+h
		if allowed := 2 + flagOf(under); times > allowed {
			t.Fatalf("the cell at %v of the picture, under the overlay: %v, was written %d times as the veil came, want %d at most", at,
				under, times, allowed)
		}
	}
	m.Dismiss()
	written, _ = m.settleCounting(t)
	if times, _ := most(written); times > 3 {
		t.Errorf("a cell of the picture was written %d times as the veil left, want once for each of the three fades at most", times)
	}
}

// One for a thing that holds, none for one that does not
func flagOf(holds bool) int {
	if holds {
		return 1
	}
	return 0
}

func TestPictureDimsWithItsCardWithEachOfItsCellsWrittenOnce(t *testing.T) {
	m := stage(t, 80, 30)
	m.Open(m.Active(), &canvas{title: "picture", picture: true})
	m.settleCounting(t)
	// Another card takes the focus, so the card of the picture dims, and its box as the two share the stage
	m.Open(m.Active(), &canvas{title: "words"})
	m.settleCounting(t)
	first := m.Active().tiles[0].card
	m.Focus(first)
	written, _ := m.settleCounting(t)
	times, cells := most(written)
	if cells < 200 {
		t.Fatalf("only %d cells of the picture changed as its card took the focus, so it was not dimmed", cells)
	}
	if times != 1 {
		t.Errorf("a cell of the picture was written %d times as its card lit up, want once", times)
	}
}

func TestPictureComesIntoViewWithItsCardWithEachOfItsCellsWrittenOnce(t *testing.T) {
	m := stage(t, 80, 30)
	card := &canvas{title: "picture", picture: true}
	m.Open(m.Active(), card)
	m.settleCounting(t)
	// The card comes into view again where it stands, so nothing but its fade and the light of its focus changes what shows
	e := m.entryOf(card)
	e.open, e.lit = fast(0), fast(0)
	e.open.Set(1)
	written, _ := m.settleCounting(t)
	times, cells := most(written)
	if cells < 500 {
		t.Fatalf("only %d cells of the picture were written as its card came into view", cells)
	}
	if times != 1 {
		t.Errorf("a cell of the picture was written %d times as its card came into view, want once", times)
	}
}

func TestRowOfWordsHoldsNoPicture(t *testing.T) {
	line := make([]uv.Cell, 12)
	for i := range line {
		line[i] = uv.Cell{Content: "a", Width: 1, Style: uv.Style{Fg: color.White}}
	}
	// A bar of a few blocks, as a meter draws, and a block alone, as a scrollbar draws
	line[3] = uv.Cell{Content: "█", Width: 1, Style: uv.Style{Fg: color.White}}
	line[7] = uv.Cell{Content: "▌", Width: 1, Style: uv.Style{Fg: color.White}}
	var marks []bool
	if got := pictured(line, func(*uv.Cell) bool { return true }, &marks); got != nil {
		t.Errorf("a row of words with a block here and there is taken for a picture: %v", got)
	}
	for i := 4; i < 10; i++ {
		line[i] = uv.Cell{Content: "▀", Width: 1, Style: uv.Style{Fg: color.White, Bg: color.Black}}
	}
	line[6] = uv.Cell{Content: " ", Width: 1, Style: uv.Style{Bg: color.Black}}
	got := pictured(line, func(c *uv.Cell) bool { return c.Style.Bg != nil }, &marks)
	for i, in := range got {
		if want := i >= 3 && i <= 9; in != want {
			t.Errorf("cell %d of a row with a picture from 3 to 9 is in the picture: %v, want %v", i, in, want)
		}
	}
	if len(got) != len(line) {
		t.Fatalf("the cells of a row of %d are marked in %d places", len(line), len(got))
	}
}

func TestRowsTakeAFadeInBandsFromTheLastOneUp(t *testing.T) {
	for _, rows := range []int{1, 3, 8, 30, 67} {
		last := 0
		for row := rows - 1; row >= 0; row-- {
			band := bandOf(row, rows)
			if band < 1 || band > int(fadeSteps) || band < last {
				t.Fatalf("row %d of %d takes a fade at step %d after a row under it took it at step %d", row, rows, band, last)
			}
			last = band
		}
		if bandOf(rows-1, rows) != 1 {
			t.Errorf("the last of %d rows takes a fade at step %d, want the first", rows, bandOf(rows-1, rows))
		}
	}
}

func TestFadingOverlayDoesNotBleedUnderlyingTextIntoBlanks(t *testing.T) {
	m := stage(t, 40, 10)
	m.View()
	// Fill underlying buffer with visible text
	for y := barHeight; y < m.height; y++ {
		for x := 0; x < m.width; x++ {
			m.buf.SetCell(x, y, &uv.Cell{Content: "X", Width: 1, Style: uv.Style{Fg: m.theme.Text, Bg: m.theme.Surface}})
		}
	}
	// Stamp a blank overlay cell at alpha = 0.5
	m.ink(10, barHeight+2, uv.Cell{Content: " ", Width: 1, Style: uv.Style{Bg: m.theme.Surface}}, 0.5)
	got := m.buf.CellAt(10, barHeight+2)
	if got == nil || got.Content != " " {
		t.Fatalf("fading blank overlay cell = %+v, want clean space without underlying text bleed", got)
	}
}

type wallOfText struct{ title string }

func (c *wallOfText) Title() string                  { return c.title }
func (c *wallOfText) Init() tea.Cmd                  { return nil }
func (c *wallOfText) Update(tea.Msg) (Card, tea.Cmd) { return c, nil }
func (c *wallOfText) View(w, h int) string {
	row := strings.Repeat("Z", w)
	lines := make([]string, h)
	for i := range lines {
		lines[i] = row
	}
	return strings.Join(lines, "\n")
}

func TestFadingOverlayDoesNotBleedBackgroundText(t *testing.T) {
	m := stage(t, 80, 25)
	m.Open(m.Active(), &wallOfText{title: "chat"})
	m.settleCounting(t)

	m.ShowOverlay(&canvas{title: "Settings > Local models"})
	m.placeOverlay()
	m.overlay.rect.Snap()
	// Advance to mid-fade (alpha < 1)
	m.Advance(0.05)
	m.owed = true
	m.View()

	x, y, w, h := m.overlay.rect.Cells()
	y += barHeight
	for oy := y; oy < y+h; oy++ {
		for ox := x; ox < x+w; ox++ {
			c := m.buf.CellAt(ox, oy)
			if c != nil && c.Content == "Z" {
				t.Fatalf("background text 'Z' bled into fading overlay at (%d,%d)", ox, oy)
			}
		}
	}
}

func TestToastClampsOversizedTextWhilePreservingTrayLog(t *testing.T) {
	m := stage(t, 120, 40)
	longMsg := strings.Join([]string{
		"line 1 of a very long error message",
		"line 2 with https://example.com/some/very/long/url",
		"line 3 with more network error details",
		"line 4 dial tcp: lookup github.com: Temporary failure in name resolution",
		"line 5 suggestion to check settings",
		"line 6 extra detail",
	}, "\n")
	m.Toast(longMsg, Error, DefaultToastTTL)
	if len(m.toasts) != 1 {
		t.Fatalf("toasts = %d, want 1", len(m.toasts))
	}
	look := m.toastRows(m.toasts[0])
	if look.chip {
		t.Fatal("expected full toast, got chip")
	}
	if len(look.rows) != maxToastLines {
		t.Fatalf("toast rows = %d, want %d", len(look.rows), maxToastLines)
	}
	// Verify the last rendered row ends with ellipsis and the notification tray retains all lines.
	lastRow := look.rows[len(look.rows)-1].cells
	var lastText strings.Builder
	for _, cell := range lastRow {
		lastText.WriteString(cell.Content)
	}
	if !strings.Contains(lastText.String(), "…") {
		t.Fatalf("last clamped toast line %q missing ellipsis", lastText.String())
	}
	if len(m.notes) != 1 || m.notes[0].text != longMsg {
		t.Fatalf("tray note text was altered or missing: %+v", m.notes)
	}
	if fullLines := m.noteLines(m.notes[0], m.noteWidth(0)); len(fullLines) < 6 {
		t.Fatalf("noteLines cache mutated: got %d lines, want >= 6", len(fullLines))
	}
}

func TestToastsDoNotPaintOverOpenCommandPalette(t *testing.T) {
	m := stage(t, 120, 40)
	m.Toast("TOAST_SENTINEL", Warn, DefaultToastTTL)
	m.settleCounting(t)

	screenText := func() string {
		var b strings.Builder
		for _, line := range m.buf.Lines {
			b.WriteString(line.Render())
			b.WriteByte('\n')
		}
		return b.String()
	}

	if !strings.Contains(screenText(), "TOAST_SENTINEL") {
		t.Fatal("expected toast sentinel on screen before opening palette")
	}

	pal := NewPalette(m.theme, []Item{{ID: "cmd1", Title: "Command One"}})
	m.ShowOverlay(pal)
	m.settleCounting(t)
	if strings.Contains(screenText(), "TOAST_SENTINEL") {
		t.Fatal("toast painted over open command palette")
	}

	m.DismissCard(pal)
	m.settleCounting(t)
	if !strings.Contains(screenText(), "TOAST_SENTINEL") {
		t.Fatal("expected toast sentinel to reappear after closing palette")
	}
}
