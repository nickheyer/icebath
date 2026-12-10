package wm

import (
	"image/color"
	"strconv"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/term"
)

// shade populates cache with n distinct colors starting at index from.
func shade(cache *shadeCache, look uint64, amount float64, from, n int) {
	shades := cache.at(look, amount)
	for i := from; i < from+n; i++ {
		shades[color.RGBA{R: uint8(i >> 16), G: uint8(i >> 8), B: uint8(i), A: 0xff}] = color.Black
		cache.size++
	}
}

func TestShadesOfAScreenOfPicturesAreKeptFromFrameToFrame(t *testing.T) {
	// Full-screen cell picture with two distinct colors per cell.
	const colors = 2 * 240 * 67
	var cache shadeCache
	shade(&cache, 1, 0.45, 0, colors)
	if kept := len(cache.at(1, 0.45)); kept != colors {
		t.Errorf("cached shades = %d, want %d", kept, colors)
	}
	if kept := len(cache.at(1, 0.25)); kept != 0 {
		t.Errorf("shades at unused strength = %d, want 0", kept)
	}
	if kept := len(cache.at(2, 0.45)); kept != 0 {
		t.Errorf("shades under unused look = %d, want 0", kept)
	}
}

func TestShadesStartOverOnceThereAreTooMany(t *testing.T) {
	var cache shadeCache
	shade(&cache, 1, 0.45, 0, maxShades+1)
	if kept := len(cache.at(1, 0.45)); kept != 0 {
		t.Errorf("shades after exceeding maxShades = %d, want 0", kept)
	}
}

// canvas is a test card rendering either a full-screen cell picture or plain text.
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

// stage creates a w-by-h window manager with one workspace.
func stage(t *testing.T, w, h int) *Model {
	t.Helper()
	m := New()
	m.SetSize(w, h)
	if m.Active() == nil {
		m.AddWorkspace("")
	}
	return m
}

// settleCounting advances frames until settled and counts how often each picture block cell changes.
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
		t.Fatal("window manager did not settle")
	}
	return written, frames
}

// most returns the highest write count for any cell and total affected cells.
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
	// Snap overlay to resting position so only fade transitions affect cell writes.
	m.placeOverlay()
	m.overlay.rect.Snap()
	written, _ := m.settleCounting(t)
	if _, cells := most(written); cells < 500 {
		t.Fatalf("only %d picture cells changed while backdrop appeared; expected picture on stage", cells)
	}
	// Three fades run on overlay open (backdrop, unfocused dim, overlay fade-in), writing each picture cell at most once per fade.
	x, y, w, h := m.overlay.rect.Cells()
	y += barHeight
	for at, times := range written {
		under := at[0] >= x && at[0] < x+w && at[1] >= y && at[1] < y+h
		if allowed := 2 + flagOf(under); times > allowed {
			t.Fatalf("picture cell %v (under overlay=%v) written %d times on veil enter, want <= %d", at,
				under, times, allowed)
		}
	}
	m.Dismiss()
	written, _ = m.settleCounting(t)
	if times, _ := most(written); times > 3 {
		t.Errorf("picture cell written %d times on veil exit, want <= 3", times)
	}
}

// flagOf converts a boolean to 1 or 0.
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
	// Focus another card so the picture card dims and resizes.
	m.Open(m.Active(), &canvas{title: "words"})
	m.settleCounting(t)
	first := m.Active().tiles[0].card
	m.Focus(first)
	written, _ := m.settleCounting(t)
	times, cells := most(written)
	if cells < 200 {
		t.Fatalf("only %d picture cells changed on focus; expected dimmed picture", cells)
	}
	if times != 1 {
		t.Errorf("picture cell written %d times on focus, want 1", times)
	}
}

func TestPictureComesIntoViewWithItsCardWithEachOfItsCellsWrittenOnce(t *testing.T) {
	m := stage(t, 80, 30)
	card := &canvas{title: "picture", picture: true}
	m.Open(m.Active(), card)
	m.settleCounting(t)
	// Replay fade-in at the card's current position.
	e := m.entryOf(card)
	e.open, e.lit = fast(0), fast(0)
	e.open.Set(1)
	written, _ := m.settleCounting(t)
	times, cells := most(written)
	if cells < 500 {
		t.Fatalf("only %d picture cells written during card fade-in", cells)
	}
	if times != 1 {
		t.Errorf("picture cell written %d times during card fade-in, want 1", times)
	}
}

func TestRowOfWordsHoldsNoPicture(t *testing.T) {
	line := make([]uv.Cell, 12)
	for i := range line {
		line[i] = uv.Cell{Content: "a", Width: 1, Style: uv.Style{Fg: color.White}}
	}
	// Short/isolated block glyphs (meter, scrollbar) should not trigger banded picture detection.
	line[3] = uv.Cell{Content: "█", Width: 1, Style: uv.Style{Fg: color.White}}
	line[7] = uv.Cell{Content: "▌", Width: 1, Style: uv.Style{Fg: color.White}}
	var marks []bool
	if got := pictured(line, func(*uv.Cell) bool { return true }, &marks); got != nil {
		t.Errorf("isolated block glyphs falsely detected as picture: %v", got)
	}
	for i := 4; i < 10; i++ {
		line[i] = uv.Cell{Content: "▀", Width: 1, Style: uv.Style{Fg: color.White, Bg: color.Black}}
	}
	line[6] = uv.Cell{Content: " ", Width: 1, Style: uv.Style{Bg: color.Black}}
	got := pictured(line, func(c *uv.Cell) bool { return c.Style.Bg != nil }, &marks)
	for i, in := range got {
		if want := i >= 3 && i <= 9; in != want {
			t.Errorf("cell %d pictured = %v, want %v", i, in, want)
		}
	}
	if len(got) != len(line) {
		t.Fatalf("pictured length = %d, want %d", len(got), len(line))
	}
}

func TestRowsTakeAFadeInBandsFromTheLastOneUp(t *testing.T) {
	for _, rows := range []int{1, 3, 8, 30, 67} {
		last := 0
		for row := rows - 1; row >= 0; row-- {
			band := bandOf(row, rows)
			if band < 1 || band > int(fadeSteps) || band < last {
				t.Fatalf("bandOf(%d, %d) = %d after previous row %d", row, rows, band, last)
			}
			last = band
		}
		if bandOf(rows-1, rows) != 1 {
			t.Errorf("bandOf(%d, %d) = %d, want 1", rows-1, rows, bandOf(rows-1, rows))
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
	// Stamp a blank overlay cell at alpha = 0.5.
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
	// Verify last rendered toast line ends with ellipsis while preserving full text in the tray log.
	lastRow := look.rows[len(look.rows)-1].cells
	var lastText strings.Builder
	for _, cell := range lastRow {
		lastText.WriteString(cell.Content)
	}
	if !strings.Contains(lastText.String(), m.theme.Glyphs.Ellipsis) {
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

// TestToastsShowQuotedTextSafely verifies that Toast and Notify strip escapes, CR, bell, bidi overrides, and TAG chars while converting tabs to spaces.
func TestToastsShowQuotedTextSafely(t *testing.T) {
	hostile := "Could not open \x1b[31mPlan\x1b]0;x\x07 the\rrelease\U0000202E now\U000E0041\x07\tdone"
	risky := func(text string) bool {
		return strings.ContainsFunc(text, func(r rune) bool {
			return r < 0x20 && r != '\n' || r >= 0x7f && r <= 0x9f || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 ||
				r >= 0xe0000 && r <= 0xe007f
		})
	}
	for name, raise := range map[string]func(m *Model){
		"Toast":  func(m *Model) { m.Toast(hostile, Error, DefaultToastTTL) },
		"Notify": func(m *Model) { m.Update(Notify(hostile, Error)()) },
	} {
		t.Run(name, func(t *testing.T) {
			m := stage(t, 120, 40)
			raise(m)
			if len(m.notes) != 1 || len(m.toasts) != 1 {
				t.Fatalf("notes = %d, toasts = %d; want 1 each", len(m.notes), len(m.toasts))
			}
			if got, want := m.notes[0].text, "Could not open Plan the\nrelease now done"; got != want {
				t.Errorf("logged text = %q, want %q", got, want)
			}
			m.settleCounting(t)
			var screen strings.Builder
			for _, line := range m.buf.Lines {
				for x := range line {
					screen.WriteString(line[x].Content)
				}
				screen.WriteByte('\n')
			}
			drawn := screen.String()
			if risky(drawn) {
				t.Errorf("rendered screen contains unsafe control characters: %q", drawn)
			}
			if !strings.Contains(drawn, "Could not open Plan the") || !strings.Contains(drawn, "release now done") {
				t.Errorf("rendered screen missing toast text: %q", drawn)
			}
		})
	}
}

// Escaped test fixtures for special Unicode sequences.
const (
	// scotland is an RGI flag sequence (black flag + tag chars + cancel tag).
	scotland = "\U0001F3F4\U000E0067\U000E0062\U000E0073\U000E0063\U000E0074\U000E007F"
	// household is a ZWJ emoji family sequence.
	household = "\U0001F468\U0000200D\U0001F469\U0000200D\U0001F467"
)

// quotes pairs hostile/valid inputs with expected rendered cell text.
var quotes = []struct{ name, line, want string }{
	{"lone carriage return mid-line", "hello\rworld", "helloworld"},
	{"bidirectional override", "evil\U0000202Egnp.exe", "evilgnp.exe"},
	{"isolates and embedding", "\U00002066left\U00002069 \U0000202Aright\U0000202C", "left right"},
	{"TAG character after letter", "a\U000E0041b", "ab"},
	{"standalone TAG character", "x\x1b[1m\U000E0041\x1b[22my", "xy"},
	{"language tag", "a\U000E0001b", "ab"},
	{"C1 control", "x\U0000009B2Jy", "x2Jy"},
	{"flag sequence", scotland + "!", scotland + "!"},
	{"ZWJ family sequence", household + "!", household + "!"},
	{"letter with combining mark", "e\U00000301!", "e\U00000301!"},
	{"cursor move, erases, and window titles", "\x1b[5;5Hab\x1b[2Jcd\x1b]0;title\x07ef\x1b[2Kgh\x1b]2;name\x1b\\ij", "abcdefghij"},
}

// quoting is a test card rendering arbitrary untrusted title and line strings.
type quoting struct {
	title string
	lines []string
}

func (c *quoting) Title() string                  { return c.title }
func (c *quoting) Init() tea.Cmd                  { return nil }
func (c *quoting) Update(tea.Msg) (Card, tea.Cmd) { return c, nil }
func (c *quoting) View(int, int) string           { return strings.Join(c.lines, "\n") }

// cellsText extracts rendered text from line with trailing spaces trimmed.
func cellsText(line uv.Line) string {
	var b strings.Builder
	for _, c := range line {
		if c.Width > 0 {
			b.WriteString(c.Content)
		}
	}
	return strings.TrimRight(b.String(), " ")
}

// misleads reports whether text contains disallowed control, C1, bidi, or non-flag TAG runes.
func misleads(text string) bool {
	return strings.ContainsFunc(strings.ReplaceAll(text, scotland, ""), func(r rune) bool {
		return r < 0x20 || r >= 0x7f && r <= 0x9f || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 || r >= 0xe0000 && r <= 0xe007f
	})
}

// misled fails if any cell in lines contains disallowed control or override runes.
func misled(t *testing.T, where string, lines []uv.Line) {
	t.Helper()
	for y, line := range lines {
		for x, c := range line {
			if misleads(c.Content) {
				t.Errorf("%s cell (%d,%d) = %q", where, x, y, c.Content)
			}
		}
	}
}

func TestCardShowsQuotedTextTheWayItReads(t *testing.T) {
	card := &quoting{title: "quotes"}
	for _, q := range quotes {
		card.lines = append(card.lines, q.line)
	}
	// Preserve CRLF as a single line break.
	card.lines = append(card.lines, "crlf\r", "after")
	m := stage(t, 120, 40)
	m.Open(m.Active(), card)
	m.settleCounting(t)
	e := m.entryOf(card)
	if e == nil || e.raw.Buffer == nil || len(e.raw.Lines) < len(card.lines) {
		t.Fatal("card view was not rendered")
	}
	for y, q := range quotes {
		if got := cellsText(e.raw.Lines[y]); got != q.want {
			t.Errorf("%s: row = %q, want %q", q.name, got, q.want)
		}
	}
	for i, want := range []string{"crlf", "after"} {
		if got := cellsText(e.raw.Lines[len(quotes)+i]); got != want {
			t.Errorf("CRLF row %d = %q, want %q", len(quotes)+i, got, want)
		}
	}
	for y, q := range quotes {
		for _, cluster := range []string{scotland, household} {
			if q.line != cluster+"!" {
				continue
			}
			width, line := ansi.StringWidth(cluster), e.raw.Lines[y]
			if line[0].Content != cluster || line[0].Width != width || line[width].Content != "!" {
				t.Errorf("%s: row starts with (%q, w=%d) then %q; want (%q, w=%d) then %q", q.name, line[0].Content, line[0].Width,
					line[width].Content, cluster, width, "!")
			}
		}
	}
	misled(t, "card content", e.raw.Lines)
	misled(t, "stage", m.buf.Lines)
}

func TestChangedLineDrawnOnItsOwnShowsQuotedTextTheWayItReads(t *testing.T) {
	card := &quoting{title: "quotes", lines: []string{"first", "second"}}
	m := stage(t, 120, 40)
	m.Open(m.Active(), card)
	m.settleCounting(t)
	e := m.entryOf(card)
	// Mutate first row in place to verify incremental single-line redraw.
	e.raw.Lines[0][0].Content = "#"
	card.lines[1] = "hello\rworld \U0000202Egnp.exe a\U000E0041b x\x1b[1m\U000E0041\x1b[22my x\U0000009B2Jy"
	e.dirty, m.owed = true, true
	m.View()
	if got := e.raw.Lines[0][0].Content; got != "#" {
		t.Fatalf("row 0 content = %q, expected incremental redraw without rewriting row 0", got)
	}
	if got, want := cellsText(e.raw.Lines[1]), "helloworld gnp.exe ab xy x2Jy"; got != want {
		t.Errorf("changed row = %q, want %q", got, want)
	}
	misled(t, "changed row", e.raw.Lines[1:2])
}

func TestTitleShowsQuotedTextTheWayItReads(t *testing.T) {
	card := &quoting{title: "hello\rworld \U0000202Egnp.exe a\U000E0041b x\U0000009B2Jy", lines: []string{"body"}}
	m := stage(t, 120, 40)
	m.Open(m.Active(), card)
	m.settleCounting(t)
	var shown strings.Builder
	for _, line := range m.buf.Lines {
		shown.WriteString(cellsText(line) + "\n")
	}
	if want := "helloworld gnp.exe ab x2Jy"; !strings.Contains(shown.String(), want) {
		t.Errorf("stage output = %q, want title %q", shown.String(), want)
	}
	misled(t, "stage", m.buf.Lines)
}

func TestCleanViewIsDrawnWithNoAllocationForItsText(t *testing.T) {
	clean := "\x1b[1;38;2;1;2;3m\U0000256D\U00002500 title \U00002500\U0000256E\x1b[m \U000000A9 10\U000000B0C \U00002014 " +
		"\U0000201Cquoted\U0000201D \U00002026 \U00002580\U00002584 e\U00000301 " + scotland + household + " \U0001F3F4 \U0000200D " +
		"\U0000FE0F \U000E0100 \U0010EEEE\U00000305 tab\tline\r\nnext"
	if hides(clean) {
		t.Fatalf("hides(%q) = true, want false", clean)
	}
	var got string
	if allocs := testing.AllocsPerRun(10, func() { got = unhide(clean) }); allocs != 0 {
		t.Errorf("clean text allocs = %v, want 0", allocs)
	}
	if got != clean {
		t.Errorf("unhide(clean) = %q, want unchanged", got)
	}
}

func TestUnhideRemovesWhatTermRemoves(t *testing.T) {
	var runes []rune
	for _, table := range []*unicode.RangeTable{unicode.Cc, unicode.Cf, unicode.Mn, unicode.Variation_Selector} {
		for _, r := range table.R16 {
			for c := rune(r.Lo); c <= rune(r.Hi); c += rune(r.Stride) {
				runes = append(runes, c)
			}
		}
		for _, r := range table.R32 {
			for c := rune(r.Lo); c <= rune(r.Hi); c += rune(r.Stride) {
				runes = append(runes, c)
			}
		}
	}
	for r := rune(0x2000); r <= 0x206f; r++ {
		runes = append(runes, r)
	}
	for r := rune(0xe0000); r <= 0xe01ef; r++ {
		runes = append(runes, r)
	}
	runes = append(runes, 'a', ' ', 0xe9, 0x2580, 0x1f3f4, 0x1f600, 0x10eeee, utf8.RuneError)
	texts := []string{
		scotland, "x" + scotland + "y", scotland + scotland, "\U000E0067" + scotland, scotland + "\U000E0041",
		"\U0001F3F4\U000E0067\U000E0062", "\U0001F3F4\U000E007F", "\U0001F3F4\U000E0001\U000E007F", "\U0001F3F4\x1b[1m\U000E0067\U000E007F",
		"\U0001F3F4\U000E0067\U000E007F\U000E007F", "\U0001F3F4",
	}
	for _, r := range runes {
		texts = append(texts, "a"+string(r)+"b")
	}
	for _, text := range texts {
		want := term.StripToolMetadata(text)
		if r, size := utf8.DecodeRuneInString(text[1:]); len(text) == size+2 && (r == '\r' || r >= 0x80 && r <= 0x9f) {
			want = "ab"
		}
		if got := unhide(text); got != want {
			t.Errorf("unhide(%q) = %q, want %q", text, got, want)
		}
		if found := hides(text); found != (want != text) {
			t.Errorf("hides(%q) = %v, want %v", text, found, want != text)
		}
	}
	// Invalid UTF-8 bytes adjacent to removed characters must not form new control sequences.
	for _, text := range []string{
		"\xe2\r\x80\xae", "\xc2\r\x85", "\xe2\U0000202E\x80\xae", "\xc2\U0000009B\x9b", "\xf3\r\xa0\x80\x81", "\xf3\U00002066\xa0\x81\x81",
	} {
		if got := unhide(text); misleads(got) || !utf8.ValidString(got) {
			t.Errorf("unhide(%q) = %q (invalid or misleading)", text, got)
		}
	}
}
