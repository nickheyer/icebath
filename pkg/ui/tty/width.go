package tty

import (
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
	"golang.org/x/text/width"
)

// enc selects how a cluster reaches the terminal: as plain text, as a DEC special graphics byte, or in a text sizing sequence.
type enc uint8

const (
	encText enc = iota
	encDEC
	encSized
)

// probeKey identifies a cluster in one encoding, which is the unit that each width measurement covers.
type probeKey struct {
	text string
	enc  enc
}

// classKey identifies a class: the clusters that share every property that terminal width tables use to decide a width.
type classKey struct {
	page  rune
	eaw   width.Kind
	tail  uint16
	runes uint8
}

// classStat tracks the probes in one class: the first width they measured, how many probes measured that width, and whether a probe
// measured a different width.
type classStat struct {
	width     int
	agree     int
	contested bool
}

// classQuorum is the number of probes in a class that must all agree before the renderer trusts the other class members to have the
// same width.
const classQuorum = 3

// widths records the cluster widths measured on the terminal, the probes that still wait for an answer, the class widths inferred from
// the measurements, and whether the terminal supports text sizing.
type widths struct {
	known   map[probeKey]int
	pending map[probeKey]time.Time
	classes map[classKey]*classStat
	sized   bool
}

// newWidths returns an empty measurement set.
func newWidths() *widths {
	return &widths{known: map[probeKey]int{}, pending: map[probeKey]time.Time{}, classes: map[classKey]*classStat{}}
}

// clear forgets every measurement. A grapheme mode change alters how the terminal measures clusters, so the old measurements no longer
// apply.
func (w *widths) clear() {
	clear(w.known)
	clear(w.pending)
	clear(w.classes)
}

// imageCellText is the rune U+10EEEE, which starts every kitty image cell.
const imageCellText = "\U0010EEEE"

// imageCell reports whether text is a kitty image cell: a cluster made from the kitty image rune and the marks for its row and column.
// Kitty defines such a cell as one column wide, and the cell colors identify the image.
func imageCell(text string) bool { return strings.HasPrefix(text, imageCellText) }

// of returns the width that the terminal gives a cluster, and false when the width is neither measured nor inferable. The renderer never
// measures a kitty cell, because a probe would draw a piece of the cell image on the probe row.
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

// learn records a measured width for a cluster in one encoding. For plain text in an inferable class, learn also counts the width toward
// the class agreement and marks the class contested when the widths differ.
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

// The tail bits identify the kinds of rune that follow the first rune in a cluster.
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

// emojiTail combines the tail bits that mark an emoji sequence. Each terminal measures emoji sequences differently.
const emojiTail = tailVS16 | tailZWJ | tailTone | tailRegional | tailTag | tailKeycap

// classOf returns the cluster class, and reports whether a width measured for one class member applies to the other class members.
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

// regionalRune reports whether r is a regional indicator letter.
func regionalRune(r rune) bool { return r >= 0x1f1e6 && r <= 0x1f1ff }

// pictographicRune reports whether r is Extended_Pictographic.
func pictographicRune(r rune) bool {
	i := sort.Search(len(pictographic), func(i int) bool { return pictographic[i][1] >= r })
	return i < len(pictographic) && pictographic[i][0] <= r
}

// fragile reports whether a cluster has a rune after which some terminals drop text or join the next cluster.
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

// widthBound returns the maximum number of columns that a cluster can advance the cursor under any width table.
func widthBound(text string) int {
	return 2 * utf8.RuneCountInString(text)
}

// decGraphics maps each character in the VT100 line drawing set to its DEC special graphics byte.
var decGraphics = map[string]byte{
	"◆": '`', "▒": 'a', "␉": 'b', "␌": 'c', "␍": 'd', "␊": 'e', "°": 'f', "±": 'g', "␤": 'h', "␋": 'i',
	"┘": 'j', "┐": 'k', "┌": 'l', "└": 'm', "┼": 'n', "⎺": 'o', "⎻": 'p', "─": 'q', "⎼": 'r', "⎽": 's',
	"├": 't', "┤": 'u', "┴": 'v', "┬": 'w', "│": 'x', "≤": 'y', "≥": 'z', "π": '{', "≠": '|', "£": '}', "·": '~',
}

// lookalikes maps each symbol that a terminal may draw wider than its laid-out width to an ASCII lookalike.
var lookalikes = func() map[rune]byte {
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
}()

// fallbacks lists the forms to try in order for a cluster that the terminal draws wider than its frame width. Each later form shows less
// of the cluster.
func fallbacks(text string) []probeKey {
	var out []probeKey
	if _, ok := decGraphics[text]; ok {
		out = append(out, probeKey{text, encDEC})
	}
	first, size := utf8.DecodeRuneInString(text)
	base := text[:size]
	if pictographicRune(first) {
		out = append(out, probeKey{base + "\ufe0e", encText})
	}
	if b, ok := lookalikes[first]; ok {
		out = append(out, probeKey{asciiText[b], encText})
	}
	if size < len(text) {
		out = append(out, probeKey{base, encText})
	}
	return append(out, probeKey{"?", encText})
}
