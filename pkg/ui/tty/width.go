package tty

import (
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
	"golang.org/x/text/width"
)

// enc selects how a cluster is encoded for the terminal.
type enc uint8

const (
	encText enc = iota
	encDEC
	encSized
)

// probeKey identifies a cluster and encoding pair for width caching.
type probeKey struct {
	text string
	enc  enc
}

// classKey groups clusters sharing terminal width-table properties.
type classKey struct {
	page  rune
	eaw   width.Kind
	tail  uint16
	runes uint8
}

// classStat tracks measured width consensus within a cluster class.
type classStat struct {
	width     int
	agree     int
	contested bool
}

// classQuorum is the number of agreeing probes required before inferring widths for other class members.
const classQuorum = 3

// widths caches measured cluster widths, pending probes, inferred class widths, and text-sizing support.
type widths struct {
	known   map[probeKey]int
	pending map[probeKey]time.Time
	classes map[classKey]*classStat
	sized   bool
}

// newWidths creates an empty width cache.
func newWidths() *widths {
	return &widths{known: map[probeKey]int{}, pending: map[probeKey]time.Time{}, classes: map[classKey]*classStat{}}
}

// clear discards all width measurements when grapheme clustering mode changes.
func (w *widths) clear() {
	clear(w.known)
	clear(w.pending)
	clear(w.classes)
}

// imageCellText is the kitty graphics placeholder rune U+10EEEE.
const imageCellText = "\U0010EEEE"

// imageCell reports whether text is a 1-column kitty image placeholder cell.
func imageCell(text string) bool { return strings.HasPrefix(text, imageCellText) }

// of returns the known or inferred display width of text in encoding e, or false if unknown.
func (w *widths) of(text string, e enc) (int, bool) {
	if e == encText && len(text) == 1 && text[0] >= 0x20 && text[0] < 0x7f {
		return 1, true
	}
	if e == encText && imageCell(text) {
		return 1, true
	}
	if n, ok := w.known[probeKey{text, e}]; ok {
		return n, true
	}
	if e != encText {
		return 0, false
	}
	k, inferable := classOf(text)
	if !inferable {
		return 0, false
	}
	if st := w.classes[k]; st != nil && !st.contested && st.agree >= classQuorum {
		return st.width, true
	}
	return 0, false
}

// learn records a measured width for text in encoding e and updates class consensus.
func (w *widths) learn(text string, e enc, n int) {
	key := probeKey{text, e}
	delete(w.pending, key)
	w.known[key] = n
	if e != encText {
		return
	}
	k, inferable := classOf(text)
	if !inferable {
		return
	}
	st := w.classes[k]
	if st == nil {
		w.classes[k] = &classStat{width: n, agree: 1}
		return
	}
	if st.width == n {
		st.agree++
	} else {
		st.contested = true
	}
}

// Tail feature bitmasks for trailing runes in a cluster.
const (
	tailVS15 uint16 = 1 << iota
	tailVS16
	tailZWJ
	tailTone
	tailMark
	tailSpacingMark
	tailRegional
	tailTag
	tailKeycap
	tailOther
)

// emojiTail marks cluster tails with terminal-dependent widths.
const emojiTail = tailVS16 | tailZWJ | tailTone | tailRegional | tailTag | tailKeycap

// classOf computes the cluster class key and reports whether its width can be inferred across the class.
func classOf(text string) (classKey, bool) {
	first, size := utf8.DecodeRuneInString(text)
	k := classKey{page: first >> 7, eaw: width.LookupRune(first).Kind()}
	n := 1
	for _, r := range text[size:] {
		n++
		switch {
		case r == 0xfe0e:
			k.tail |= tailVS15
		case r == 0xfe0f:
			k.tail |= tailVS16
		case r == 0x200d:
			k.tail |= tailZWJ
		case r >= 0x1f3fb && r <= 0x1f3ff:
			k.tail |= tailTone
		case regionalRune(r):
			k.tail |= tailRegional
		case r >= 0xe0020 && r <= 0xe007f:
			k.tail |= tailTag
		case r == 0x20e3:
			k.tail |= tailKeycap
		case unicode.In(r, unicode.Mn, unicode.Me):
			k.tail |= tailMark
		case unicode.Is(unicode.Mc, r):
			k.tail |= tailSpacingMark
		default:
			k.tail |= tailOther
		}
	}
	k.runes = uint8(min(n, 4))
	return k, !pictographicRune(first) && !regionalRune(first) && k.tail&emojiTail == 0
}

// regionalRune reports whether r is a regional indicator symbol.
func regionalRune(r rune) bool { return r >= 0x1f1e6 && r <= 0x1f1ff }

// pictographicRune reports whether r has the Extended_Pictographic Unicode property.
func pictographicRune(r rune) bool {
	i := sort.Search(len(pictographic), func(i int) bool { return pictographic[i][1] >= r })
	return i < len(pictographic) && pictographic[i][0] <= r
}

// fragile reports whether text contains trailing runes that can cause terminals to drop or merge adjacent characters.
func fragile(text string) bool {
	_, size := utf8.DecodeRuneInString(text)
	for _, r := range text[size:] {
		switch {
		case r == 0x200d, r >= 0xfe00 && r <= 0xfe0f, r >= 0xe0100 && r <= 0xe01ef:
			return true
		case unicode.In(r, unicode.Cf, unicode.Me):
			return true
		case unicode.In(r, unicode.Mn, unicode.Mc) && norm.NFD.PropertiesString(string(r)).CCC() == 0:
			return true
		}
	}
	return false
}

// widthBound returns an upper bound on display width in columns for text.
func widthBound(text string) int {
	return 2 * utf8.RuneCountInString(text)
}

// decGraphics maps VT100 line-drawing characters to DEC special graphics bytes, built on first use.
var decGraphics = sync.OnceValue(func() map[string]byte {
	return map[string]byte{
		"◆": '`', "▒": 'a', "␉": 'b', "␌": 'c', "␍": 'd', "␊": 'e', "°": 'f', "±": 'g', "␤": 'h', "␋": 'i',
		"┘": 'j', "┐": 'k', "┌": 'l', "└": 'm', "┼": 'n', "⎺": 'o', "⎻": 'p', "─": 'q', "⎼": 'r', "⎽": 's',
		"├": 't', "┤": 'u', "┴": 'v', "┬": 'w', "│": 'x', "≤": 'y', "≥": 'z', "π": '{', "≠": '|', "£": '}', "·": '~',
	}
})

// lookalikes maps box-drawing and symbol characters to single-width ASCII equivalents, built on first use.
var lookalikes = sync.OnceValue(func() map[rune]byte {
	m := map[rune]byte{}
	put := func(b byte, rs string) {
		for _, r := range rs {
			m[r] = b
		}
	}
	put('-', "─━═╌╍┄┅┈┉╴╶╸╺⎺⎻⎼⎽–—―‒⁃−")
	put('|', "│┃║╎╏┆┇┊┋╵╷╹╻▏▎▍▌▐▕")
	put('+', "┌┐└┘├┤┬┴┼┏┓┗┛┣┫┳┻╋╔╗╚╝╠╣╦╩╬╭╮╯╰╒╓╕╖╘╙╛╜╞╟╡╢╤╥╧╨╪╫┍┎┑┒┕┖┙┚┝┞┟┠┡┢┥┦┧┨┩┪┭┮┯┰┱┲┵┶┷┸┹┺┽┾┿╀╁╂╃╄╅╆╇╈╉╊±")
	put('#', "█▓▒░▀▄▁▂▃▅▆▇▉▊▋■◼◾")
	put('.', "\u2026⋯·•∙⋅°")
	put('*', "★☆✦✧✱✲✳✴✵✶✷✸✹✺◆◇●○◉◎◯□▢▣▲△▼▽▶▷◀◁►◄※⁂")
	put('<', "←⇐⟵◂‹«")
	put('>', "→⇒⟶▸›»❯➜➤➔")
	put('^', "↑⇑▴")
	put('v', "↓⇓▾✓✔")
	put('x', "×✕✖✗✘")
	put('/', "÷⁄∕")
	put('"', "“”„‟″")
	put('\'', "‘'‚‛′")
	put('?', "�")
	return m
})

// fallbacks returns ordered fallback encodings to try when a cluster renders wider than laid out.
func fallbacks(text string) []probeKey {
	var out []probeKey
	if _, ok := decGraphics()[text]; ok {
		out = append(out, probeKey{text, encDEC})
	}
	first, size := utf8.DecodeRuneInString(text)
	base := text[:size]
	if pictographicRune(first) {
		out = append(out, probeKey{base + "\ufe0e", encText})
	}
	if b, ok := lookalikes()[first]; ok {
		out = append(out, probeKey{asciiText(b), encText})
	}
	if size < len(text) {
		out = append(out, probeKey{base, encText})
	}
	return append(out, probeKey{"?", encText})
}
