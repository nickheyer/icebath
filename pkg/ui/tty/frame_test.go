package tty

import (
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/term"
)

// Test fixtures; non-ASCII characters are written as Go escapes.
const (
	// scotland is a flag emoji tag sequence.
	scotland = "\U0001F3F4\U000E0067\U000E0062\U000E0073\U000E0063\U000E0074\U000E007F"
	// household is a ZWJ family emoji sequence.
	household = "\U0001F468\U0000200D\U0001F469\U0000200D\U0001F467"
	// concealed sets conceal and bold on the middle word within an italic colored span.
	concealed = "\x1b[3;38;2;10;20;30mopen \x1b[8;1mword\x1b[28;22m shut\x1b[m"
)

// quoted lists sanitized test cases; the first seven strip misleading controls and the rest pass through intact.
var quoted = []struct{ name, line, want string }{
	{"lone CR mid-line", "hello\rworld", "helloworld"},
	{"bidi override", "evil\U0000202Egnp.exe", "evilgnp.exe"},
	{"isolates and embedding", "\U00002066left\U00002069 \U0000202Aright\U0000202C", "left right"},
	{"TAG character after letter", "a\U000E0041b", "ab"},
	{"standalone TAG character", "x\x1b[1m\U000E0041\x1b[22my", "xy"},
	{"language tag", "a\U000E0001b", "ab"},
	{"C1 control", "x\U0000009B2Jy", "x2Jy"},
	{"flag sequence", scotland + "!", scotland + "!"},
	{"ZWJ family sequence", household + "!", household + "!"},
	{"combining mark", "e\U00000301!", "e\U00000301!"},
	{"cursor move, erases, and window titles", "\x1b[5;5Hab\x1b[2Jcd\x1b]0;title\x07ef\x1b[2Kgh\x1b]2;name\x1b\\ij", "abcdefghij"},
}

// reads tests both row-by-row parsing and whole-screen fallback triggered by a multi-line window title.
var reads = []struct{ name, lead string }{
	{"row by row", ""},
	{"in one pass", "\x1b]0;t\n\x07"},
}

// graphemes wraps uv.Buffer with GraphemeWidth sizing.
type graphemes struct{ *uv.Buffer }

func (graphemes) WidthMethod() uv.WidthMethod { return ansi.GraphemeWidth }

// rowText returns the trimmed text content of frame row y.
func rowText(f *Frame, y int) string {
	var b strings.Builder
	for _, c := range f.Row(y) {
		if !c.covered() {
			b.WriteString(c.Text)
		}
	}
	return strings.TrimRight(b.String(), " ")
}

// misleads reports whether text contains unstripped control, bidi, or non-flag TAG runes.
func misleads(text string) bool {
	return strings.ContainsFunc(strings.ReplaceAll(text, scotland, ""), func(r rune) bool {
		return r < 0x20 || r >= 0x7f && r <= 0x9f || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 || r >= 0xe0000 && r <= 0xe007f
	})
}

// runesOf collects all runes from a unicode.RangeTable.
func runesOf(table *unicode.RangeTable) []rune {
	var out []rune
	for _, r := range table.R16 {
		for c := rune(r.Lo); c <= rune(r.Hi); c += rune(r.Stride) {
			out = append(out, c)
		}
	}
	for _, r := range table.R32 {
		for c := rune(r.Lo); c <= rune(r.Hi); c += rune(r.Stride) {
			out = append(out, c)
		}
	}
	return out
}

func TestViewShowsQuotedTextTheWayItReads(t *testing.T) {
	for _, read := range reads {
		for _, tc := range quoted {
			t.Run(read.name+"/"+tc.name, func(t *testing.T) {
				ps := newParser(newLinkTable())
				var f Frame
				ps.parse(&f, read.lead+tc.line+"\nnext", 40, 2)
				if got := rowText(&f, 0); got != tc.want {
					t.Errorf("row 0 = %q, want %q", got, tc.want)
				}
				if got := rowText(&f, 1); got != "next" {
					t.Errorf("row 1 = %q, want %q", got, "next")
				}
				for i, c := range f.Cells {
					if misleads(c.Text) || c.Rider != "" || c.After != "" {
						t.Errorf("cell %d: text=%q rider=%q after=%q", i, c.Text, c.Rider, c.After)
					}
				}
			})
		}
	}
}

func TestCarriageReturnBeforeLineFeedStaysOneLineBreak(t *testing.T) {
	for _, read := range reads {
		ps := newParser(newLinkTable())
		var f Frame
		ps.parse(&f, read.lead+"one\r\ntwo\r\r\nthree", 10, 3)
		for y, want := range []string{"one", "two", "three"} {
			if got := rowText(&f, y); got != want {
				t.Errorf("%s: row %d = %q, want %q", read.name, y, got, want)
			}
		}
	}
}

func TestFlagAndJoinedFamilyEachStayOneCellOfTheirWidth(t *testing.T) {
	for _, cluster := range []string{scotland, household} {
		width := ansi.StringWidth(cluster)
		check := func(how string, row []Cell) {
			t.Helper()
			if row[0].Text != cluster || int(row[0].Width) != width {
				t.Fatalf("%s: first cell = %q (width %d), want %q (width %d)", how, row[0].Text, row[0].Width, cluster, width)
			}
			for x := 1; x < width; x++ {
				if !row[x].covered() {
					t.Errorf("%s: cell %d = %q, expected covered", how, x, row[x].Text)
				}
			}
			if row[width].Text != "!" {
				t.Errorf("%s: trailing cell = %q, want %q", how, row[width].Text, "!")
			}
		}
		for _, read := range reads {
			ps := newParser(newLinkTable())
			var f Frame
			ps.parse(&f, read.lead+cluster+"!", 10, 1)
			check(read.name, f.Row(0))
		}
		buf := graphemes{uv.NewBuffer(10, 1)}
		uv.NewStyledString(cluster+"!").Draw(buf, uv.Rect(0, 0, 10, 1))
		ps := newParser(newLinkTable())
		var f Frame
		var prev []uv.Line
		ps.fill(&f, buf.Lines, &prev, 10, 1)
		check("from composed cells", f.Row(0))
	}
}

func TestConcealedWordShowsWithItsOtherAttributes(t *testing.T) {
	const shown = "open word shut"
	italic := Style{Fg: RGB(10, 20, 30), Attrs: AttrItalic}
	ways := map[string]func(ps *parser, f *Frame){
		"composed cells": func(ps *parser, f *Frame) {
			buf := graphemes{uv.NewBuffer(20, 1)}
			uv.NewStyledString(concealed).Draw(buf, uv.Rect(0, 0, 20, 1))
			var prev []uv.Line
			ps.fill(f, buf.Lines, &prev, 20, 1)
		},
	}
	for _, read := range reads {
		ways["a view read "+read.name] = func(ps *parser, f *Frame) { ps.parse(f, read.lead+concealed, 20, 1) }
	}
	for name, fill := range ways {
		ps := newParser(newLinkTable())
		var f Frame
		fill(ps, &f)
		if got := rowText(&f, 0); got != shown {
			t.Fatalf("%s: row 0 = %q, want %q", name, got, shown)
		}
		for x, c := range f.Row(0)[:len(shown)] {
			want := italic
			if x >= len("open ") && x < len("open word") {
				want.Attrs |= AttrBold
			}
			if c.Style != want {
				t.Errorf("%s: cell %q at %d style = %+v, want %+v", name, c.Text, x, c.Style, want)
			}
		}
	}
}

func TestRowsOfQuotedTextAreParsedAgainOnlyWhenTheyChange(t *testing.T) {
	lines := make([]string, len(quoted))
	for y, tc := range quoted {
		lines[y] = tc.line
	}
	view := strings.Join(lines, "\n")
	ps := newParser(newLinkTable())
	var f Frame
	ps.parse(&f, view, 40, len(lines))
	clear(ps.changed)
	if allocs := testing.AllocsPerRun(10, func() { ps.parse(&f, view, 40, len(lines)) }); allocs != 0 {
		t.Errorf("re-parsing unchanged view allocated %v times, want 0", allocs)
	}
	for y, changed := range ps.changed {
		if changed {
			t.Errorf("row %d (%q) was unexpectedly re-parsed", y, lines[y])
		}
	}
	for y, tc := range quoted {
		if got := rowText(&f, y); got != tc.want {
			t.Errorf("row %d = %q, want %q", y, got, tc.want)
		}
	}
}

func TestComposedCellsReachTheFrameTheWayTheyRead(t *testing.T) {
	const w = 40
	var lines, wants []string
	for _, tc := range quoted {
		// Skip CR cases here because uv.Buffer applies CR overwrite before composition.
		if strings.Contains(tc.line, "\r") {
			continue
		}
		lines, wants = append(lines, tc.line), append(wants, tc.want)
	}
	buf := graphemes{uv.NewBuffer(w, len(lines))}
	for y, line := range lines {
		uv.NewStyledString(line).Draw(buf, uv.Rect(0, y, w, 1))
	}
	ps := newParser(newLinkTable())
	var f Frame
	var prev []uv.Line
	ps.fill(&f, buf.Lines, &prev, w, len(lines))
	for y, want := range wants {
		if got := rowText(&f, y); got != want {
			t.Errorf("row %d (from %q) = %q, want %q", y, lines[y], got, want)
		}
	}
	for i, c := range f.Cells {
		if misleads(c.Text) || c.Rider != "" || c.After != "" {
			t.Errorf("cell %d: text=%q rider=%q after=%q", i, c.Text, c.Rider, c.After)
		}
	}
}

func TestCellsMadeAnyWayReachTheFrameTheWayTheyRead(t *testing.T) {
	for _, tc := range []struct {
		name, content, text, rider, after string
		width                             int
	}{
		{"lone CR", "\r", " ", "", "", 1},
		{"CR between letters", "a\rb", "ab", "", "", 1},
		{"ESC", "\x1b", " ", "", "", 1},
		{"DEL", "\x7f", " ", "", "", 1},
		{"C1 byte", "\x9b", " ", "", "", 1},
		{"letter with truncated UTF-8", "a\xe2", "a\U0000FFFD", "", "", 1},
		{"orphan UTF-8 continuation bytes", "\x80\xae", "\U0000FFFD", "", "", 1},
		{"replacement rune", "\U0000FFFD", "\U0000FFFD", "", "", 1},
		{"erase before letter", "\x1b[2Jx", "x", "", "", 1},
		{"window title after letter", "x\x1b]0;title\x07", "x", "", "", 1},
		{"bidi override", "\U0000202E", " ", "", "", 1},
		{"letter with isolate", "a\U00002066", "a", "", "", 1},
		{"TAG character after letter", "a\U000E0041", "a", "", "", 1},
		{"C1 control", "\U0000009B", " ", "", "", 1},
		{"leading kitty placement", "\x1b_Ga=p,i=2883584,C=1\x1b\\x", "x", "\x1b_Ga=p,i=2883584,C=1\x1b\\", "", 1},
		{"trailing sixel", "x\x1bP0;1;q#0~\x1b\\", "x", "", "\x1bP0;1;q#0~\x1b\\", 1},
		{"privacy message", "\x1b^note\x1b\\x", "x", "", "", 1},
		{"sync output DCS", "\x1bP=1s\x1b\\x", "x", "", "", 1},
		{"kitty delete", "\x1b_Ga=d\x1b\\x", "x", "", "", 1},
		{"DCS sequence", "\x1bP1$r\x1b\\x", "x", "", "", 1},
		{"combining mark", "e\U00000301", "e\U00000301", "", "", 1},
		{"flag sequence", scotland, scotland, "", "", 2},
		{"ZWJ family sequence", household, household, "", "", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := make(uv.Line, 4)
			for x := range src {
				src[x] = uv.EmptyCell
			}
			src[0] = uv.Cell{Content: tc.content, Width: tc.width, Style: uv.Style{Fg: ansi.BasicColor(2), Attrs: uv.AttrConceal | uv.AttrBold}}
			for x := 1; x < tc.width; x++ {
				src[x] = uv.Cell{}
			}
			ps := newParser(newLinkTable())
			var f Frame
			var prev []uv.Line
			ps.fill(&f, []uv.Line{src}, &prev, len(src), 1)
			c := f.Row(0)[0]
			if c.Text != tc.text || c.Rider != tc.rider || c.After != tc.after || int(c.Width) != tc.width {
				t.Errorf("cell = %q (width %d, rider %q, after %q), want %q (width %d, rider %q, after %q)", c.Text, c.Width, c.Rider,
					c.After, tc.text, tc.width, tc.rider, tc.after)
			}
			if want := (Style{Fg: Basic(2), Attrs: AttrBold}); c.Style != want {
				t.Errorf("cell style = %+v, want %+v", c.Style, want)
			}
		})
	}
}

func TestCleanTextIsKeptWithNoAllocation(t *testing.T) {
	clean := "\x1b[1;38;2;1;2;3m\U0000256D\U00002500 title \U00002500\U0000256E\x1b[m \U000000A9 10\U000000B0C \U00002014 " +
		"\U0000201Cquoted\U0000201D \U00002026 \U00002580\U00002584 e\U00000301 " + scotland + household + " \U0001F3F4 \U0000200D " +
		"\U0000FE0F \U000E0100 \U0010EEEE\U00000305 tab\tline\r\nnext"
	if hides(clean) {
		t.Fatalf("%q should not trigger hides()", clean)
	}
	var got string
	if allocs := testing.AllocsPerRun(10, func() { got = unhide(clean) }); allocs != 0 {
		t.Errorf("unhide(clean) allocated %v times, want 0", allocs)
	}
	if got != clean {
		t.Errorf("unhide(clean) = %q, want unchanged", got)
	}
	src := uv.Line{
		{Content: "a", Width: 1}, {Content: "\U000000E9", Width: 1}, {Content: "\U00002580", Width: 1}, {Content: scotland, Width: 2}, {},
		{Content: household, Width: 2}, {}, {Content: "\U0010EEEE\U00000305", Width: 1}, {Content: "e\U00000301", Width: 1},
		{Content: " ", Width: 1},
	}
	ps := newParser(newLinkTable())
	row := make([]Cell, len(src))
	if allocs := testing.AllocsPerRun(10, func() { ps.fillRow(row, src, len(src)) }); allocs != 0 {
		t.Errorf("fillRow(clean) allocated %v times, want 0", allocs)
	}
	for x, c := range src {
		if c.Width > 0 && row[x].Text != c.Content {
			t.Errorf("cell %d = %q, want %q", x, row[x].Text, c.Content)
		}
	}
}

func TestUnhideRemovesWhatTermRemoves(t *testing.T) {
	var runes []rune
	for _, table := range []*unicode.RangeTable{unicode.Cc, unicode.Cf, unicode.Mn, unicode.Variation_Selector} {
		runes = append(runes, runesOf(table)...)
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
	// Invalid UTF-8 bytes around stripped runes must not merge into valid UTF-8.
	for _, text := range []string{
		"\xe2\r\x80\xae", "\xc2\r\x85", "\xe2\U0000202E\x80\xae", "\xc2\U0000009B\x9b", "\xf3\r\xa0\x80\x81", "\xf3\U00002066\xa0\x81\x81",
	} {
		if got := unhide(text); misleads(got) || !utf8.ValidString(got) {
			t.Errorf("unhide(%q) = %q (invalid or misleading)", text, got)
		}
	}
}

func TestOnlyRendererGraphicsRideOnCells(t *testing.T) {
	for _, read := range reads {
		for _, tc := range []struct {
			name, seq string
			want      bool
		}{
			{"sync output DCS", "\x1bP=1s\x1b\\", false},
			{"termcap query DCS", "\x1bP+q74657374\x1b\\", false},
			{"kitty delete", "\x1b_Ga=d\x1b\\", false},
			{"kitty low image id", "\x1b_Ga=p,i=1\x1b\\", false},
			{"kitty file transfer", "\x1b_Ga=t,t=f,i=2883584;L2V0Yy9wYXNzd2Q=\x1b\\", false},
			{"privacy message", "\x1b^note\x1b\\", false},
			{"kitty placement", "\x1b_Ga=p,i=2883584,C=1\x1b\\", true},
			{"sixel DCS", "\x1bP0;1;q#0~\x1b\\", true},
		} {
			t.Run(read.name+"/"+tc.name, func(t *testing.T) {
				ps := newParser(newLinkTable())
				var f Frame
				ps.parse(&f, read.lead+tc.seq+"x", 10, 1)
				c := f.Row(0)[0]
				if c.Text != "x" {
					t.Fatalf("cell text = %q, want %q", c.Text, "x")
				}
				wantRider := ""
				if tc.want {
					wantRider = tc.seq
				}
				if c.Rider != wantRider || c.After != "" {
					t.Errorf("rider=%q after=%q, want rider=%q after=\"\"", c.Rider, c.After, wantRider)
				}
			})
		}
	}
}
