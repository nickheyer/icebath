package cards

import (
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// viParse turns written keys into vi keys: <esc>, <cr>, <bs>, <c-r>, <nl>, <del>, <left>, <right>, <up>, <down>, <home> and <end> name
// the named keys and <lt> a less-than sign, and every other character is typed
func viParse(typed string) []viKey {
	names := map[string]viKey{"esc": viEsc, "cr": viEnter, "bs": viBack, "c-r": viRedo, "nl": viNewline, "del": viDelete, "left": viLeft,
		"right": viRight, "up": viUp, "down": viDown, "home": viHome, "end": viEnd, "lt": '<'}
	var out []viKey
	for rest := []rune(typed); len(rest) > 0; {
		if end := slices.Index(rest, '>'); rest[0] == '<' && end > 0 {
			if k, ok := names[string(rest[1:end])]; ok {
				out, rest = append(out, k), rest[end+1:]
				continue
			}
		}
		out, rest = append(out, viKey(rest[0])), rest[1:]
	}
	return out
}

// viFeed feeds the keys to the vi state alone and returns the text, the cursor, and the last thing the box was asked to do besides. A
// send empties the text and returns to insert mode the way the box does, and the box's own undo, redo and paste are left out.
func viFeed(v *vi, t []rune, at int, typed string) ([]rune, int, viDid) {
	var last viDid
	for _, k := range viParse(typed) {
		var did viDid
		t, at, did = v.press(t, at, k)
		for {
			if did.copied || did.missed != "" || did.do != viDoNothing {
				last = did
			}
			if did.do == viDoSend {
				t, at = nil, 0
				v.mode, v.cmd, v.typing = viInsert, viCmd{}, viTyping{}
			}
			if did.do == viDoNothing || len(v.queue) == 0 {
				break
			}
			v.waiting = false
			t, at, did = v.run(t, at)
		}
	}
	return t, at, last
}

// viRun feeds the keys through the vi keys alone from normal mode, with the text and the cursor given, and returns the text, the cursor
// and the mode's word after them
func viRun(text string, cursor int, typed string) (string, int, string) {
	v := &vi{on: true, mode: viNormal}
	t, at, _ := viFeed(v, []rune(text), cursor, typed)
	return string(t), at, v.word()
}

// viRow is a row of the tables: the text and the cursor, the keys, and the text, the cursor and the mode after them, NORMAL when the
// mode is left empty
type viRow struct {
	text  string
	at    int
	typed string
	want  string
	to    int
	mode  string
}

// viTable checks each row through viRun
func viTable(t *testing.T, cases []viRow) {
	t.Helper()
	for _, c := range cases {
		mode := c.mode
		if mode == "" {
			mode = "NORMAL"
		}
		if text, at, got := viRun(c.text, c.at, c.typed); text != c.want || at != c.to || got != mode {
			t.Errorf("%q at %d with %q gave %q at %d in %s, want %q at %d in %s", c.text, c.at, c.typed, text, at, got, c.want, c.to, mode)
		}
	}
}

// viBox returns a focused box with vi keys on that holds the text in normal mode, with the cursor at the offset
func viBox(text string, cursor int) *Composer {
	km := keys.Default()
	km.SetVi(true)
	c := NewComposer(theme.Blackwall(), km, "", nil)
	c.SetFocus(true)
	settle(c, c.SetValueAt(text, cursor))
	c.vi.mode = viNormal
	return c
}

// viType gives the box the keys the way the window does: a named key as the action its key is bound to, and a typed character to Update
func viType(c *Composer, typed string) {
	actions := map[viKey]string{viEsc: "vi.escape", viRedo: "vi.redo", viEnter: "composer.send", viBack: "text.delete.back",
		viDelete: "text.delete.forward", viNewline: "text.newline", viLeft: "text.left", viRight: "text.right", viUp: "composer.up",
		viDown: "composer.down", viHome: "text.line.start", viEnd: "text.line.end"}
	for _, k := range viParse(typed) {
		if id, named := actions[k]; named {
			settle(c, c.Action(id))
			continue
		}
		settle(c, c.Update(tea.KeyPressMsg{Code: rune(k), Text: string(rune(k))}))
	}
}

// viState returns the box's text, the vi cursor and the mode's word
func viState(c *Composer) (string, int, string) {
	at := c.Offset()
	if c.vi.visual() {
		at = c.vi.at
	}
	return c.Value(), at, c.vi.word()
}

// viBoxTable checks each row through a box, the keys going in as the window gives them
func viBoxTable(t *testing.T, cases []viRow) {
	t.Helper()
	for _, row := range cases {
		mode := row.mode
		if mode == "" {
			mode = "NORMAL"
		}
		c := viBox(row.text, row.at)
		viType(c, row.typed)
		if text, at, got := viState(c); text != row.want || at != row.to || got != mode {
			t.Errorf("box %q at %d with %q gave %q at %d in %s, want %q at %d in %s", row.text, row.at, row.typed, text, at, got, row.want,
				row.to, mode)
		}
	}
}

const (
	// viWords has words, punctuation and a run of blanks on one line
	viWords = "foo bar.baz  qux"
	// viLinesText has a line with two words, an indented line, an empty line and a last line
	viLinesText = "one two\n  three\n\nfour"
)

func TestViMotions(t *testing.T) {
	viTable(t, []viRow{
		{viWords, 0, "l", viWords, 1, ""},
		{viWords, 2, "h", viWords, 1, ""},
		{viWords, 0, "h", viWords, 0, ""},
		{viWords, 0, "$", viWords, 15, ""},
		{viWords, 5, "0", viWords, 0, ""},
		{"  hi", 3, "^", "  hi", 2, ""},
		{viWords, 0, "w", viWords, 4, ""},
		{viWords, 4, "w", viWords, 7, ""},
		{viWords, 4, "W", viWords, 13, ""},
		{viWords, 0, "e", viWords, 2, ""},
		{viWords, 2, "e", viWords, 6, ""},
		{viWords, 4, "E", viWords, 10, ""},
		{viWords, 8, "b", viWords, 7, ""},
		{viWords, 4, "b", viWords, 0, ""},
		{viWords, 13, "B", viWords, 4, ""},
		{viWords, 8, "ge", viWords, 7, ""},
		{viWords, 13, "gE", viWords, 10, ""},
		{viWords, 0, "fa", viWords, 5, ""},
		{viWords, 0, "ta", viWords, 4, ""},
		{viWords, 4, "Fo", viWords, 2, ""},
		{viWords, 4, "To", viWords, 3, ""},
		{viWords, 0, "fa;", viWords, 9, ""},
		{viWords, 0, "fa;,", viWords, 5, ""},
		{viWords, 0, "ta;", viWords, 8, ""},
		{viWords, 0, "fy", viWords, 0, ""},
		{viWords, 0, "5|", viWords, 4, ""},
		{viLinesText, 1, "j", viLinesText, 9, ""},
		{viLinesText, 1, "jj", viLinesText, 16, ""},
		{viLinesText, 1, "jjj", viLinesText, 18, ""},
		{viLinesText, 18, "k", viLinesText, 16, ""},
		{viLinesText, 18, "kk", viLinesText, 9, ""},
		{viLinesText, 0, "G", viLinesText, 17, ""},
		{viLinesText, 18, "gg", viLinesText, 0, ""},
		{viLinesText, 0, "}", viLinesText, 16, ""},
		{viLinesText, 0, "}}", viLinesText, 20, ""},
		{viLinesText, 18, "{", viLinesText, 16, ""},
		{viLinesText, 1, "+", viLinesText, 10, ""},
		{viLinesText, 18, "-", viLinesText, 16, ""},
		{viLinesText, 4, "_", viLinesText, 0, ""},
		{viLinesText, 4, "w", viLinesText, 10, ""},
		{viLinesText, 10, "w", viLinesText, 16, ""},
		{viLinesText, 14, "e", viLinesText, 20, ""},
		{viLinesText, 0, "$", viLinesText, 6, ""},
		{"a (b [c] d) e", 0, "%", "a (b [c] d) e", 10, ""},
		{"a (b [c] d) e", 10, "%", "a (b [c] d) e", 2, ""},
		{"a (b [c] d) e", 5, "%", "a (b [c] d) e", 7, ""},
		{viWords, 0, "<right>", viWords, 1, ""},
		{viWords, 0, "<end>", viWords, 15, ""},
		{viWords, 5, "<home>", viWords, 0, ""},
		{viLinesText, 1, "<down>", viLinesText, 9, ""},
		{viLinesText, 9, "<up>", viLinesText, 1, ""},
		{viLinesText, 8, "<bs>", viLinesText, 6, ""},
		{viLinesText, 6, " ", viLinesText, 8, ""},
	})
}

func TestViCounts(t *testing.T) {
	viTable(t, []viRow{
		{viWords, 0, "3l", viWords, 3, ""},
		{viWords, 0, "10l", viWords, 10, ""},
		{viWords, 0, "2w", viWords, 7, ""},
		{viWords, 0, "2fa", viWords, 9, ""},
		{viLinesText, 0, "2G", viLinesText, 10, ""},
		{viLinesText, 0, "2$", viLinesText, 14, ""},
		{"a b c d e", 0, "d2w", "c d e", 0, ""},
		{"a b c d e", 0, "2d2w", "e", 0, ""},
		{viWords, 0, "3x", " bar.baz  qux", 0, ""},
		{"a\nb\nc", 0, "2dd", "c", 0, ""},
		{"a\nb\nc\nd", 0, "2dj", "d", 0, ""},
		{"a\nb\nc", 0, "3>>", "    a\n    b\n    c", 4, ""},
		{"a\nb\nc\nd", 0, "3J", "a b c\nd", 3, ""},
		{"abc", 0, "5~", "ABC", 2, ""},
		{"", 0, "3ihi<esc>", "hihihi", 5, ""},
		{"x", 0, "2ofoo<esc>", "x\nfoo\nfoo", 8, ""},
		{"ab", 0, "yl2p", "aaab", 2, ""},
		{"a\nb", 0, `"a2yyP`, "a\nb\na\nb", 0, ""},
		{"a\nb", 0, `2"ayyP`, "a\nb\na\nb", 0, ""},
	})
}

func TestViOperators(t *testing.T) {
	const words = "one two three"
	viTable(t, []viRow{
		// d with a motion, an object and doubled
		{words, 0, "dw", "two three", 0, ""},
		{words, 5, "diw", "one  three", 4, ""},
		{words, 5, "daw", "one three", 4, ""},
		{words, 0, "dd", "", 0, ""},
		{words, 0, "de", " two three", 0, ""},
		{words, 0, "dt ", " two three", 0, ""},
		{words, 4, "d$", "one ", 3, ""},
		{"one two", 4, "dw", "one ", 3, ""},
		{"a (b) c", 2, "d%", "a  c", 2, ""},
		{"a\nb\nc", 0, "dj", "c", 0, ""},
		{"a\nb", 0, "dk", "a\nb", 0, ""},
		{"a\nb\nc", 2, "dG", "a", 0, ""},
		{"a\nb\nc", 2, "dgg", "c", 0, ""},
		// A paragraph motion from a line's start takes whole lines, and from within a line it stops at the end of the paragraph
		{"a\nb\n\nc", 0, "d}", "\nc", 0, ""},
		{"ab\ncd\n\ne", 1, "d}", "a\n\ne", 0, ""},
		// c with a motion, an object and doubled
		{words, 4, "cwxx<esc>", "one xx three", 5, ""},
		{words, 9, "ciwyy<esc>", "one two yy", 9, ""},
		{"a\nb c\nd", 2, "ccnew<esc>", "a\nnew\nd", 4, ""},
		// y with a motion, an object and doubled
		{words, 0, "ywP", "one one two three", 3, ""},
		{words, 5, "yiwP", "one twotwo three", 6, ""},
		{"a\nb", 0, "yyp", "a\na\nb", 2, ""},
		// > and < with a motion, an object and doubled, four spaces a step
		{"a\nb", 0, ">>", "    a\nb", 4, ""},
		{"a\nb", 0, ">j", "    a\n    b", 4, ""},
		{"a\nb\n\nc", 0, ">ip", "    a\n    b\n\nc", 4, ""},
		{"      a", 0, "<<", "  a", 2, ""},
		{"    a\n    b", 0, "<j", "a\nb", 0, ""},
		{"    a\n    b\n\nc", 4, "<ip", "a\nb\n\nc", 0, ""},
		// g~, gu and gU with a motion, an object and doubled
		{"Hello World", 0, "g~w", "hELLO World", 0, ""},
		{"aB c", 0, "g~iw", "Ab c", 0, ""},
		{"aB", 0, "g~~", "Ab", 0, ""},
		{"ABC DEF", 0, "guw", "abc DEF", 0, ""},
		{"ABC def", 0, "guiw", "abc def", 0, ""},
		{"ABC", 1, "guu", "abc", 1, ""},
		{"abc def", 0, "gUw", "ABC def", 0, ""},
		{"abc def", 0, "gUiw", "ABC def", 0, ""},
		{"abc", 1, "gUU", "ABC", 1, ""},
		{"abc", 1, "gUgU", "ABC", 1, ""},
		// The shorthands
		{"ab", 1, "x", "a", 0, ""},
		{"ab", 1, "<del>", "a", 0, ""},
		{"ab", 1, "X", "b", 0, ""},
		{"abc", 1, "D", "a", 0, ""},
		{"abc", 1, "Cx<esc>", "ax", 1, ""},
		{"abc", 0, "sz<esc>", "zbc", 0, ""},
		{"abc", 0, "Sq<esc>", "q", 0, ""},
		{"a\nb", 2, "YP", "a\nb\nb", 2, ""},
		{"a\nb", 0, "J", "a b", 1, ""},
		{"a\n  b", 0, "J", "a b", 1, ""},
		{"a \nb", 0, "J", "a b", 2, ""},
		{"a\n  b", 0, "gJ", "a  b", 1, ""},
		{"abc", 0, "2rx", "xxc", 1, ""},
		{"abc", 0, "4rx", "abc", 0, ""},
		{"abc", 1, "~", "aBc", 2, ""},
		// An operator then Esc drops it, and a key that is no motion drops it too
		{words, 0, "d<esc>w", words, 4, ""},
		{words, 0, "dQw", words, 4, ""},
	})
}

func TestViObjects(t *testing.T) {
	const quoted = `say "hi there" (a (b) c) [x] {y} <z>`
	viTable(t, []viRow{
		{viWords, 5, "diw", "foo .baz  qux", 4, ""},
		{viWords, 5, "diW", "foo   qux", 4, ""},
		{"foo bar.baz qux", 5, "daw", "foo.baz qux", 3, ""},
		{"foo bar.baz qux", 5, "daW", "foo qux", 4, ""},
		{"foo bar.baz qux", 3, "diw", "foobar.baz qux", 3, ""},
		{"a\nb\n\nc\nd", 0, "dip", "\nc\nd", 0, ""},
		{"a\nb\n\nc\nd", 0, "dap", "c\nd", 0, ""},
		{quoted, 8, `di"`, `say "" (a (b) c) [x] {y} <z>`, 5, ""},
		{quoted, 0, `di"`, `say "" (a (b) c) [x] {y} <z>`, 5, ""},
		{quoted, 8, `da"`, `say (a (b) c) [x] {y} <z>`, 4, ""},
		{quoted, 5, `ci"yo<esc>`, `say "yo" (a (b) c) [x] {y} <z>`, 6, ""},
		{`a "b\"c" d`, 4, `di"`, `a "" d`, 3, ""},
		{"a 'b' c", 3, "di'", "a '' c", 3, ""},
		{"a `b` c", 3, "da`", "a c", 2, ""},
		{quoted, 19, "di(", `say "hi there" (a () c) [x] {y} <z>`, 19, ""},
		{quoted, 19, "dib", `say "hi there" (a () c) [x] {y} <z>`, 19, ""},
		{quoted, 20, "di)", `say "hi there" (a () c) [x] {y} <z>`, 19, ""},
		{quoted, 19, "2di(", `say "hi there" () [x] {y} <z>`, 16, ""},
		{quoted, 22, "da(", `say "hi there"  [x] {y} <z>`, 15, ""},
		{quoted, 26, "di[", `say "hi there" (a (b) c) [] {y} <z>`, 26, ""},
		{quoted, 26, "da]", `say "hi there" (a (b) c)  {y} <z>`, 25, ""},
		{quoted, 30, "diB", `say "hi there" (a (b) c) [x] {} <z>`, 30, ""},
		{quoted, 30, "ci}Q<esc>", `say "hi there" (a (b) c) [x] {Q} <z>`, 30, ""},
		{quoted, 34, "di<lt>", `say "hi there" (a (b) c) [x] {y} <>`, 34, ""},
		{quoted, 34, "da>", `say "hi there" (a (b) c) [x] {y} `, 32, ""},
		// A closing bracket alone on its line stays out with its indent, so i( takes the lines between the brackets
		{"foo(\n    bar\n)", 7, "di(", "foo(\n)", 5, ""},
		{"abc", 1, "di(", "abc", 1, ""},
	})
}

func TestViPutAndRegisters(t *testing.T) {
	viTable(t, []viRow{
		{"foo bar", 0, `"ayiww"ap`, "foo bfooar", 7, ""},
		{"foo bar", 0, `"ayiww"Ayiw0"aP`, "foobarfoo bar", 5, ""},
		{"a\nb", 0, `"ayy"Ayyj"aP`, "a\na\na\nb", 2, ""},
		{"foo bar", 0, "dwP", "foo bar", 3, ""},
		{"foo bar", 0, `yiwwdiw"0P`, "foofoo ", 5, ""},
		{"foo bar", 0, `yiww"_diwP`, "foofoo ", 5, ""},
		{"a\nb\nc", 0, `dddd"2p`, "c\na", 2, ""},
		{"a\nb\nc", 0, `dddd"1p.`, "c\nb\na", 4, ""},
		{"", 0, `ihi<esc>".p`, "hihi", 3, ""},
		{"foo", 0, `/o<cr>"/P`, "fooo", 1, ""},
		{"foo bar", 0, "yiwwviwp0P", "barfoo foo", 2, ""},
		{"foo bar", 0, "yiwwviwP0P", "foofoo foo", 2, ""},
		{"ab", 0, "ylgp", "aab", 2, ""},
		{"a\nb", 0, "yyP", "a\na\nb", 0, ""},
		{"abc", 0, `"qp`, "abc", 0, ""},
		{"abc", 0, `"!yy`, "abc", 0, ""},
	})
	t.Run("the clipboard registers copy through the box and put with its paste", func(t *testing.T) {
		v := &vi{on: true, mode: viNormal}
		if _, _, did := viFeed(v, []rune("foo bar"), 0, `"+yiw`); !did.copied || did.copy != "foo" {
			t.Errorf("a yank into + copied %+v, want foo", did)
		}
		if _, _, did := viFeed(v, []rune("foo"), 0, `"*yy`); !did.copied || did.copy != "foo\n" {
			t.Errorf("a yank of the line into * copied %+v, want the line", did)
		}
		if r, ok := v.read('"'); !ok || r.text != "foo\n" || !r.lines {
			t.Errorf("the unnamed register holds %+v after a yank into *, want the line", r)
		}
		text, at, did := viFeed(v, []rune("foo"), 0, `"+p`)
		if did.do != viDoPaste || did.n != 1 || string(text) != "foo" || at != 1 {
			t.Errorf(`"+p asked %+v with %q at %d, want a paste after the cursor's character`, did, string(text), at)
		}
		text, at, did = viFeed(v, []rune("foo"), 0, `2"+P`)
		if did.do != viDoPaste || did.n != 2 || at != 0 {
			t.Errorf(`2"+P asked %+v at %d with %q, want two pastes at the cursor`, did, at, string(text))
		}
	})
	t.Run("a delete goes to the small delete register or to register 1", func(t *testing.T) {
		v := &vi{on: true, mode: viNormal}
		viFeed(v, []rune("foo bar\nbaz"), 0, "dwdd")
		if r, _ := v.read('-'); r.text != "foo " {
			t.Errorf("the small delete register holds %q, want the word", r.text)
		}
		if r, _ := v.read('1'); r.text != "bar\n" || !r.lines {
			t.Errorf("register 1 holds %+v, want the deleted line", r)
		}
	})
}

func TestViReplaceMode(t *testing.T) {
	viTable(t, []viRow{
		{"xyz", 0, "Rab", "abz", 2, "REPLACE"},
		{"xyz", 0, "Rab<esc>", "abz", 1, ""},
		{"xy", 0, "Rabcd<esc>", "abcd", 3, ""},
		{"xyz", 0, "Rab<bs><bs><esc>", "xyz", 0, ""},
		{"xy", 0, "Rabc<bs><esc>", "ab", 1, ""},
		{"xyzw", 0, "2Rab<esc>", "abab", 3, ""},
		{"xyzw", 0, "Rab<esc>l.", "abab", 3, ""},
		{"xyz", 0, "Ra<nl>b<esc>", "a\nbz", 2, ""},
	})
	t.Run("replace mode shows an underline and its word", func(t *testing.T) {
		c := viBox("xyz", 0)
		viType(c, "R")
		c.View(80, c.Height())
		if cur := c.Cursor(); cur == nil || cur.Shape != tea.CursorUnderline {
			t.Errorf("the cursor in replace mode is %+v, want an underline", cur)
		}
		if note := c.noteText(); note != "REPLACE" {
			t.Errorf("the line above the input says %q, want the mode", note)
		}
		viType(c, "ab<bs>")
		if text, at, mode := viState(c); text != "ayz" || at != 1 || mode != "REPLACE" {
			t.Errorf("replace mode in the box left %q at %d in %s", text, at, mode)
		}
		viType(c, "<esc>u")
		if text, _, _ := viState(c); text != "xyz" {
			t.Errorf("an undo after a replace left %q, want the text before the replace", text)
		}
	})
}

func TestViVisual(t *testing.T) {
	viTable(t, []viRow{
		{"abc", 0, "vl", "abc", 1, "VISUAL"},
		{"abc", 0, "vld", "c", 0, ""},
		{"abc", 0, "vlx", "c", 0, ""},
		{"ab\ncd", 1, "vjd", "a", 0, ""},
		{"ab\ncd", 0, "v$d", "cd", 0, ""},
		{"a\nb\nc", 2, "Vd", "a\nc", 2, ""},
		{"a\nb\nc", 0, "Vjd", "c", 0, ""},
		{"a\nb\nc", 0, "VjyP", "a\nb\na\nb\nc", 0, ""},
		{"foo bar", 0, "vey$p", "foo barfoo", 9, ""},
		{"foo bar", 0, "wvey", "foo bar", 4, ""},
		{"abcd", 0, "vllo", "abcd", 0, "VISUAL"},
		{"abcd", 0, "lvllohd", "", 0, ""},
		{"abCd", 0, "vlll~", "ABcD", 0, ""},
		{"foo bar", 0, "veU", "FOO bar", 0, ""},
		{"FOO", 0, "veu", "foo", 0, ""},
		{"a", 0, "V>", "    a", 4, ""},
		{"a", 0, "V2>", "        a", 8, ""},
		{"a\nb\nc", 0, "VjJ", "a b\nc", 1, ""},
		{"abc", 0, "vlrx", "xxc", 0, ""},
		{"foo bar", 0, "vecX<esc>", "X bar", 0, ""},
		{"abc", 0, "vlv", "abc", 1, ""},
		{"abc", 0, "Vv", "abc", 0, "VISUAL"},
		{"abc", 0, "vV", "abc", 0, "VISUAL LINE"},
		{"abc", 0, "vl<esc>", "abc", 1, ""},
		{"abc", 0, "vl<esc>0gvd", "c", 0, ""},
		{"foo bar", 5, "viwd", "foo ", 3, ""},
		{"a\nb\n\nc", 0, "vipd", "\nc", 0, ""},
	})
	t.Run("the selection runs from the anchor past the cursor's character", func(t *testing.T) {
		for _, row := range []struct {
			text, typed string
			near, far   int
		}{
			{"abcd", "vll", 0, 3},
			{"abcd", "vllo", 3, 0},
			{"ab\ncd", "Vj", 0, 5},
		} {
			v := &vi{on: true, mode: viNormal}
			var did viDid
			text, at := []rune(row.text), 0
			for _, k := range viParse(row.typed) {
				text, at, did = v.press(text, at, k)
			}
			if did.near != row.near || did.far != row.far {
				t.Errorf("%q selects from %d to %d, want %d to %d", row.typed, did.near, did.far, row.near, row.far)
			}
		}
	})
	t.Run("the box shows the selection as its own and a bar for the caret", func(t *testing.T) {
		c := viBox("abc", 0)
		viType(c, "vl")
		if got := c.ta.SelectedText(); got != "ab" {
			t.Errorf("the box selects %q, want ab", got)
		}
		if text, at, mode := viState(c); text != "abc" || at != 1 || mode != "VISUAL" {
			t.Errorf("visual mode in the box left %q at %d in %s", text, at, mode)
		}
		c.View(80, c.Height())
		if cur := c.Cursor(); cur == nil || cur.Shape != tea.CursorBar {
			t.Errorf("the cursor in visual mode is %+v, want a bar", cur)
		}
		viType(c, "h")
		if got := c.ta.SelectedText(); got != "a" {
			t.Errorf("the box selects %q after h, want a", got)
		}
		viType(c, "d")
		if text, at, mode := viState(c); text != "bc" || at != 0 || mode != "NORMAL" || c.ta.HasSelection() {
			t.Errorf("a delete of the selection left %q at %d in %s, selection %v", text, at, mode, c.ta.HasSelection())
		}
	})
	t.Run("a selection made outside the vi keys becomes visual mode", func(t *testing.T) {
		c := viBox("abcd", 0)
		c.Action("text.select.right")
		if !c.vi.visual() || c.vi.anchor != 0 || c.vi.at != 0 {
			t.Errorf("a selection key left mode %v from %d to %d, want visual mode on the first character", c.vi.mode, c.vi.anchor, c.vi.at)
		}
	})
}

func TestViRepeat(t *testing.T) {
	viTable(t, []viRow{
		{"abcd", 0, "x..", "d", 0, ""},
		{"a b c", 0, "dw.", "c", 0, ""},
		{"abcdefg", 0, "3x.", "g", 0, ""},
		{"abcdefgh", 0, "2x3.", "fgh", 0, ""},
		{"a\nb", 0, "ihi<esc>j.", "hia\nhib", 5, ""},
		{"a\nb", 0, "A!<esc>j.", "a!\nb!", 4, ""},
		{"aa bb cc", 0, "cwX<esc>w.", "X X cc", 2, ""},
		{"foo bar", 0, "ciwX<esc>w.", "X X", 2, ""},
		{"a", 0, "2ox<esc>.", "a\nx\nx\nx\nx", 8, ""},
		{"abcdefgh", 0, "vlld.", "gh", 0, ""},
		{"a", 0, ">>.", "        a", 8, ""},
		{"abc", 0, ".", "abc", 0, ""},
		{"a\nb\nc", 0, "J.", "a b c", 3, ""},
		{"abc", 0, "rxl.", "xxc", 1, ""},
		{"abc", 0, "~.", "ABc", 2, ""},
		{"ab", 0, "ylp.", "aaab", 2, ""},
		{"a bc d", 0, "ixy<left>z<esc>w.", "xzya zbc d", 5, ""},
	})
}

func TestViMacros(t *testing.T) {
	viTable(t, []viRow{
		{"abcd", 0, "qaxq@a", "cd", 0, ""},
		{"abcde", 0, "qaxq2@a", "de", 0, ""},
		{"abcde", 0, "qaxq@a@@", "de", 0, ""},
		{"a\nb", 0, "qaA!<esc>jq@a", "a!\nb!", 4, ""},
		{"abcdefg", 0, "qaxqqAxq@a", "efg", 0, ""},
		{"abc", 0, "qa@aq@a", "abc", 0, ""},
		{"abcd", 0, "qaxq@a.", "d", 0, ""},
		{"abcd", 0, `qaxq"ap`, "bxcd", 1, ""},
		{"x\nabc", 0, `yiwj@"`, "x\nbc", 2, ""},
		{"abc", 0, "@b", "abc", 0, ""},
	})
	t.Run("the box records keys it takes itself and names the register on the line above", func(t *testing.T) {
		c := viBox("a\nb", 0)
		viType(c, "qa")
		if note := c.noteText(); note != "NORMAL recording @a" {
			t.Errorf("the line above the input says %q while recording", note)
		}
		viType(c, "A!<esc><down>q")
		if r, _ := c.vi.read('a'); r.text != "A!\x1b"+string(rune(viDown)) {
			t.Errorf("the macro holds %q", r.text)
		}
		viType(c, "@a")
		if text, at, mode := viState(c); text != "a!\nb!" || at != 4 || mode != "NORMAL" {
			t.Errorf("the macro played in the box left %q at %d in %s", text, at, mode)
		}
	})
}

func TestViSearch(t *testing.T) {
	const text = "foo bar foo baz foo"
	viTable(t, []viRow{
		{text, 0, "/foo<cr>", text, 8, ""},
		{text, 0, "/foo<cr>n", text, 16, ""},
		{text, 0, "/foo<cr>nn", text, 0, ""},
		{text, 0, "/foo<cr>2n", text, 0, ""},
		{text, 0, "/foo<cr>N", text, 0, ""},
		{text, 8, "?foo<cr>", text, 0, ""},
		{text, 8, "?foo<cr>n", text, 16, ""},
		{text, 0, "/fox<bs>o<cr>", text, 8, ""},
		{text, 0, "/foo<esc>", text, 0, ""},
		{text, 0, "/<bs>l", text, 1, ""},
		{text, 0, "/bar<cr>0/<cr>", text, 4, ""},
		{text, 0, "d/baz<cr>", "baz foo", 0, ""},
		{text, 8, "d?bar<cr>", "foo foo baz foo", 4, ""},
		{text, 0, "v/baz<cr>d", "az foo", 0, ""},
		{text, 1, "*", text, 8, ""},
		{text, 9, "#", text, 0, ""},
		{text, 1, "*n", text, 16, ""},
		{"foo food foo", 0, "*", "foo food foo", 9, ""},
		{"foo food foo", 0, "g*", "foo food foo", 4, ""},
		{text, 0, "/zzz<cr>", text, 0, ""},
	})
	t.Run("a search that finds nothing says what it missed", func(t *testing.T) {
		v := &vi{on: true, mode: viNormal}
		if _, at, did := viFeed(v, []rune(text), 0, "/zzz<cr>"); did.missed != "zzz" || at != 0 {
			t.Errorf("the missed search left %+v at %d", did, at)
		}
	})
	t.Run("the search is typed on the line above the input with the caret after it", func(t *testing.T) {
		c := viBox(text, 0)
		viType(c, "d/fo")
		if note := c.noteText(); note != "NORMAL d/fo" {
			t.Errorf("the line above the input says %q", note)
		}
		if ctx := c.ViContext(); ctx != keys.ViInsert {
			t.Errorf("the context while a search is typed is %q", ctx)
		}
		c.View(80, c.Height())
		cur := c.Cursor()
		if cur == nil || cur.Y != 0 || cur.X != space.Lead+ansi.StringWidth("NORMAL d/fo") || cur.Shape != tea.CursorBar {
			t.Errorf("the caret while a search is typed is %+v", cur)
		}
		viType(c, "o<cr>")
		if text, at, mode := viState(c); text != "foo baz foo" || at != 0 || mode != "NORMAL" {
			t.Errorf("the search motion in the box left %q at %d in %s", text, at, mode)
		}
	})
}

func TestViUndoRedo(t *testing.T) {
	viBoxTable(t, []viRow{
		{"foo bar baz", 0, "dwdwu", "bar baz", 0, ""},
		{"foo bar baz", 0, "dwdwuu", "foo bar baz", 0, ""},
		{"foo bar baz", 0, "dwdwuu<c-r>", "bar baz", 0, ""},
		{"foo bar baz", 0, "dwdw2u", "foo bar baz", 0, ""},
		{"foo bar baz", 0, "dwdwuu2<c-r>", "baz", 0, ""},
		// An insert is one step, and so is a change that enters insert mode
		{"x", 0, "ihello <esc>u", "x", 0, ""},
		{"old text", 0, "cwnew<esc>u", "old text", 0, ""},
		{"old text", 0, "cwnew<esc>u<c-r>", "new text", 2, ""},
		// A macro and the repeat key each make one step
		{"abcdef", 0, "qaxxq@au", "cdef", 0, ""},
		{"abc", 0, "x.u", "bc", 0, ""},
		// Keys a macro queued behind an undo run once the undo is done
		{"abc", 1, "qaxulq@a", "abc", 2, ""},
	})
}

func TestViOffChangesNothing(t *testing.T) {
	km := keys.Default()
	c := NewComposer(theme.Blackwall(), km, "", nil)
	c.SetFocus(true)
	viType(c, "dd<esc>")
	if c.Value() != "dd" || c.Offset() != 2 {
		t.Errorf("without vi keys the box holds %q at %d, want the typed keys", c.Value(), c.Offset())
	}
	if ctx := c.ViContext(); ctx != "" {
		t.Errorf("without vi keys the box wants the context %q", ctx)
	}
	c.Fit(80)
	if h := c.Height(); h != minInputRows {
		t.Errorf("without vi keys the box takes %d rows, want %d", h, minInputRows)
	}
	c.Hint = "Message the agent"
	if note := c.noteText(); note != c.Hint {
		t.Errorf("without vi keys the line above the input says %q", note)
	}
	c.View(80, c.Height())
	if cur := c.Cursor(); cur == nil || cur.Shape != tea.CursorBlock {
		t.Errorf("without vi keys the cursor is %+v", cur)
	}
	t.Run("vi keys add the line above the input and turning them off takes it away", func(t *testing.T) {
		km := keys.Default()
		c := NewComposer(theme.Blackwall(), km, "", nil)
		c.SetFocus(true)
		c.Fit(80)
		km.SetVi(true)
		if h := c.Height(); h != minInputRows+1 {
			t.Errorf("with vi keys the box takes %d rows, want one more than %d", h, minInputRows)
		}
		viType(c, "ab<esc>3d")
		if c.vi.mode != viNormal || !c.vi.pending() {
			t.Fatalf("the box is in mode %v with %q half typed", c.vi.mode, c.vi.pend())
		}
		km.SetVi(false)
		if h := c.Height(); h != minInputRows {
			t.Errorf("after vi keys went off the box takes %d rows", h)
		}
		if c.vi.on || c.vi.mode != viInsert || c.vi.pending() {
			t.Errorf("turning vi keys off left mode %v with %q half typed", c.vi.mode, c.vi.pend())
		}
		viType(c, "x")
		if c.Value() != "axb" {
			t.Errorf("after vi keys went off typing gave %q, want the key typed", c.Value())
		}
	})
}

func TestViContext(t *testing.T) {
	km := keys.Default()
	contexts := func(ctx string) []string { return []string{ctx, keys.Session, keys.Text} }
	if got := km.Lookup(contexts(keys.ViNormal), keys.Press("ctrl+r")); len(got) == 0 || got[0] != "vi.redo" {
		t.Errorf("ctrl+r in normal mode fires %v, want redo", got)
	}
	if got := km.Lookup(contexts(keys.ViNormal), keys.Press("esc")); len(got) == 0 || got[0] != "session.stop" {
		t.Errorf("esc in normal mode with nothing half typed fires %v, want the session's escape", got)
	}
	if got := km.Lookup(contexts(keys.ViInsert), keys.Press("esc")); len(got) == 0 || got[0] != "vi.escape" {
		t.Errorf("esc in insert mode fires %v, want the box's escape", got)
	}

	c := NewComposer(theme.Blackwall(), km, "", nil)
	c.SetFocus(true)
	c.History = &recorded{entries: []Entry{{Text: "sent before"}}}
	if ctx := c.ViContext(); ctx != "" {
		t.Errorf("with vi keys off the context is %q", ctx)
	}
	km.SetVi(true)
	steps := []struct {
		typed, ctx, word string
	}{
		{"", keys.ViInsert, "INSERT"},
		{"ab<esc>", keys.ViNormal, "NORMAL"},
		{"3", keys.ViInsert, "NORMAL"},
		{"<esc>", keys.ViNormal, "NORMAL"},
		{"d", keys.ViInsert, "NORMAL"},
		{"<esc>", keys.ViNormal, "NORMAL"},
		{`"a`, keys.ViInsert, "NORMAL"},
		{"<esc>f", keys.ViInsert, "NORMAL"},
		{"<esc>/", keys.ViInsert, "NORMAL"},
		{"<esc>v", keys.ViInsert, "VISUAL"},
		{"V", keys.ViInsert, "VISUAL LINE"},
		{"<esc>", keys.ViNormal, "NORMAL"},
		{"R", keys.ViInsert, "REPLACE"},
		{"<esc>qa", keys.ViNormal, "NORMAL"},
		{"q", keys.ViNormal, "NORMAL"},
	}
	for _, step := range steps {
		viType(c, step.typed)
		if ctx, word := c.ViContext(), c.vi.word(); ctx != step.ctx || word != step.word {
			t.Errorf("after %q the context is %q in %s, want %q in %s", step.typed, ctx, word, step.ctx, step.word)
		}
	}
	c.View(80, c.Height())
	if cur := c.Cursor(); cur == nil || cur.Shape != tea.CursorBlock {
		t.Errorf("the cursor in normal mode is %+v, want a block", cur)
	}
	if note := c.noteText(); note != "NORMAL" {
		t.Errorf("the line above the input says %q in normal mode", note)
	}
	c.Hint = "Message the agent"
	if note := c.noteText(); note != "NORMAL · Message the agent" {
		t.Errorf("the line above the input says %q with a hint", note)
	}

	t.Run("no context while the history search, the suggestions or the stash have the keys", func(t *testing.T) {
		c.Action("composer.history.search")
		if !c.Searching() || c.ViContext() != "" {
			t.Errorf("the history search left the context %q", c.ViContext())
		}
		c.Action("session.stop")
		// The search put back the text it started from and keeps the suggestions quiet for it, so the text changes first
		viType(c, "ic")
		c.Offer(c.Value(), []Offer{{Text: "abc"}}, 0)
		if !c.Completing() || c.ViContext() != "" {
			t.Errorf("the suggestions left the context %q", c.ViContext())
		}
		c.Offer(c.Value(), nil, 0)
		viType(c, "<esc>")
		c.Offer(c.Value(), []Offer{{Text: "abc"}}, 0)
		if c.Completing() {
			t.Error("suggestions showed in normal mode")
		}
		c.stash.Push(Stashed{Text: "kept"})
		c.stash.Open()
		if c.ViContext() != "" {
			t.Errorf("the stash left the context %q", c.ViContext())
		}
	})
}
