package redact

import (
	"cmp"
	"slices"
	"sort"
	"strings"

	"github.com/dlclark/regexp2/v2"
)

// A token split by control or zero width characters (sk-abc\x1bdef..., ghp_abc\n123...) or wrapped in terminal colour codes
// (\x1b[32msk-...\x1b[0m) escapes the contiguous matchers. The split pass matches on a shadow copy of the text with that noise taken out
// and masks the span of the original each match maps back to, the noise taken out of what the mask is given.

// Control and zero width characters, which split a token without being seen
func control(r rune) bool {
	return r <= 0x1f || r == 0x7f || r >= 0x200b && r <= 0x200f || r >= 0x2028 && r <= 0x202f || r == 0x2060 || r == 0xfeff
}

// Whether a rune may stand in a token of any carried pattern: the union of their body classes, the / of 1//0 and the + and / of base64
// glc_ tokens among them. = is not, so a KEY=value separator never lets a match run on; only base64 padding at a token's end may be it
func bodyRune(r rune) bool {
	return r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || strings.ContainsRune("_-.+/", r)
}

// Runes of the complete escape sequence that starts at rune i, 0 for none: a 7 or 8 bit CSI, an nF escape such as the ESC ( B of
// tput sgr0, SS2 or SS3 with the character after it (ESC O A), or ESC 7, 8, =, > or M. Taking out only the ESC would leave [32m or (B
// glued to a token's head, whose last letter defeats the left bound of the matchers. A sequence is read only where an introducer stands,
// so an orphan ESC never makes the live text up to a later sequence noise, and string sequences (OSC, DCS) are not read, as an
// unterminated one would make every ESC read to the end of the text
func escapeAt(r []rune, i int) int {
	csi := -1
	switch {
	case r[i] == 0x9b:
		csi = i + 1
	case r[i] == 0x1b && i+1 < len(r) && r[i+1] == '[':
		csi = i + 2
	case r[i] != 0x1b || i+1 >= len(r):
		return 0
	}
	if csi >= 0 {
		j := csi
		for j < len(r) && r[j] >= 0x30 && r[j] <= 0x3f {
			j++
		}
		for j < len(r) && r[j] >= 0x20 && r[j] <= 0x2f {
			j++
		}
		if j < len(r) && r[j] >= 0x40 && r[j] <= 0x7e {
			return j + 1 - i
		}
		return 0
	}
	switch c := r[i+1]; {
	case c >= 0x20 && c <= 0x2f:
		j := i + 1
		for j < len(r) && r[j] >= 0x20 && r[j] <= 0x2f {
			j++
		}
		if j < len(r) && r[j] >= 0x30 && r[j] <= 0x7e {
			return j + 1 - i
		}
	case c == 'N' || c == 'O':
		if i+2 < len(r) && r[i+2] > 0x1f && r[i+2] != 0x7f {
			return 3
		}
	case strings.ContainsRune("78=>M", c):
		return 2
	}
	return 0
}

// A text with its noise taken out: whole escape sequences and lone control characters
type shadow struct {
	// The text without its noise
	*runes
	// Whether each rune of the original is noise
	noise []bool
	// Rune of the original each rune of the shadow is
	orig []int
}

// The text with its noise taken out
func shade(text string) shadow {
	return shadeOf(textRunes(text))
}

func shadeOf(o *runes) shadow {
	sh := shadow{noise: make([]bool, len(o.r))}
	var kept []rune
	for i := 0; i < len(o.r); {
		if o.r[i] == 0x1b || o.r[i] == 0x9b {
			if n := escapeAt(o.r, i); n > 0 {
				for k := i; k < i+n; k++ {
					sh.noise[k] = true
				}
				i += n
				continue
			}
		}
		if control(o.r[i]) {
			sh.noise[i] = true
		} else {
			kept = append(kept, o.r[i])
			sh.orig = append(sh.orig, i)
		}
		i++
	}
	sh.runes = runeText(kept)
	return sh
}

// A span of runes of a text a pass masks, and whether it is plain: a contiguous token that the contiguous pass masks, which the split pass
// masks only as part of a span that is not
type span struct {
	start, end int
	plain      bool
}

// The spans in order with overlapping ones merged; a merged span is plain only when all its parts are
func union(spans []span) []span {
	slices.SortFunc(spans, func(a, b span) int {
		if c := cmp.Compare(a.start, b.start); c != 0 {
			return c
		}
		if c := cmp.Compare(a.end, b.end); c != 0 {
			return c
		}
		return cmp.Compare(boolRank(a.plain), boolRank(b.plain))
	})
	var out []span
	for _, s := range spans {
		if n := len(out); n > 0 && s.start < out[n-1].end {
			out[n-1].end = max(out[n-1].end, s.end)
			out[n-1].plain = out[n-1].plain && s.plain
			continue
		}
		out = append(out, s)
	}
	return out
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Each match of a matcher of p in s, left to right as finditer gives them, and after each the first match that starts inside it and runs
// past its end: in 1//0...log-sk-abc.<key> the 1//0 match ends at the dot while the sk- inside it runs on through <key>, which finditer
// never sees. The search from inside a match steps over the matches it holds (sk-...-hf_<key>-x_1//0...) and stops at the first that
// runs past it or starts after it; each search starts past the last, so the scan stays linear
func (p *prefixes) swallowed(re *regexp2.Regexp, s *runes, yield func(m *regexp2.Match) bool) {
	m := p.next(re, s, 0)
	for m != nil {
		if !yield(m) {
			return
		}
		end := m.RuneIndex + m.RuneLength
		var after *regexp2.Match
		for pos := m.RuneIndex + 1; ; {
			inner := p.next(re, s, pos)
			if inner == nil || inner.RuneIndex >= end {
				// The first match at or past the end is the one finditer gives next
				after = inner
				break
			}
			if inner.RuneIndex+inner.RuneLength > end {
				if !yield(inner) {
					return
				}
				after = p.next(re, s, max(end, m.RuneIndex+1))
				break
			}
			pos = inner.RuneIndex + inner.RuneLength
		}
		m = after
	}
}

// Text with the tokens of p split by noise masked by the mask given, the noise taken out of what it is given. A span is replaced only
// when its live characters are all token characters and no KEY= name follows it, so a match never takes prose in. Both matchers find
// candidates on the shadow: the glued one finds a token glued to an identifier (log-1//0...) and drops those the contiguous pass would
// keep (scikit-learn), judged on the live text up to the first tab or line break, which that pass never reads across
// (task_sk-learn<TAB>Installed2024Version stays whole); the plain one finds what one skipped glued run can swallow, so a pass never masks
// less than either matcher alone. Overlapping spans mask as one, and a span that ends inside a plain glued token the contiguous pass would
// mask takes that token in, which the contiguous pass would no longer see whole
func maskSplit(text string, with func(string) string, p *prefixes) string {
	if !strings.ContainsFunc(text, func(r rune) bool { return control(r) || r == 0x9b }) {
		return text
	}
	o := textRunes(text)
	sh := shadeOf(o)
	if len(sh.r) == len(o.r) {
		return text
	}
	spans := candidates(nil, o, sh, p, p.plain, false)
	spans = candidates(spans, o, sh, p, p.glued, true)
	if len(spans) == 0 {
		return text
	}
	p.swallowed(p.glued, o, func(m *regexp2.Match) bool {
		end := m.RuneIndex + m.RuneLength
		if !gluedIdentifier(o.r, m.RuneIndex, o.slice(m.RuneIndex, end)) {
			spans = append(spans, span{m.RuneIndex, end, true})
		}
		return true
	})
	var b strings.Builder
	pos := 0
	for _, s := range union(spans) {
		if s.plain {
			continue
		}
		b.WriteString(o.slice(pos, s.start))
		var live strings.Builder
		for k := s.start; k < s.end; k++ {
			if !sh.noise[k] {
				live.WriteString(o.slice(k, k+1))
			}
		}
		b.WriteString(with(live.String()))
		pos = s.end
	}
	b.WriteString(o.slice(pos, len(o.r)))
	return b.String()
}

// The spans of the original to mask for each match of the matcher on the shadow, appended to spans. A span that crosses a line break and
// whose raw text already holds a plain token is a complete token followed by another line (ghp_<token>\nbutton keeps button), so it is
// never joined across the break: it is clipped to its first line, which masks only when it is a token split by noise
// (sk-<head>\x1b<mid>\n... must not show <mid>) or glued to noise on its left (\x1b[32msk-<token>\n..., where the escape's last letter
// defeats the contiguous pass's left bound). A clean first line with a clean left edge is the contiguous pass's
func candidates(spans []span, o *runes, sh shadow, p *prefixes, re *regexp2.Regexp, glued bool) []span {
	p.swallowed(re, sh.runes, func(m *regexp2.Match) bool {
		bodyStart, bodyEnd := m.RuneIndex, m.RuneIndex+m.RuneLength
		start, end := sh.orig[bodyStart], sh.orig[bodyEnd-1]+1
		if glued {
			var field strings.Builder
			for k := start; k < end && o.r[k] != '\t' && o.r[k] != '\n' && o.r[k] != '\r'; k++ {
				if !sh.noise[k] {
					field.WriteString(o.slice(k, k+1))
				}
			}
			if gluedIdentifier(sh.r, bodyStart, field.String()) {
				return true
			}
		}
		if lineBreak := slices.IndexFunc(o.r[start:end], func(c rune) bool { return c == '\n' || c == '\r' }); lineBreak >= 0 &&
			p.next(p.plain, runeText(o.r[start:end]), 0) != nil {
			lineEnd := sort.SearchInts(sh.orig, start+lineBreak)
			end = sh.orig[lineEnd-1] + 1
			gluedLeft := start > 0 && sh.noise[start-1]
			if !(gluedLeft || slices.Contains(sh.noise[start:end], true)) || !p.token(sh.r[bodyStart:lineEnd]) {
				return true
			}
		}
		live := end
		for live > start && o.r[live-1] == '=' {
			live--
		}
		for k := start; k < live; k++ {
			if !sh.noise[k] && !bodyRune(o.r[k]) {
				return true
			}
		}
		if end < len(o.r) && o.r[end] == '=' {
			return true
		}
		spans = append(spans, span{start, end, false})
		return true
	})
	return spans
}

// Text with every token of p's glued matcher masked by the mask given, the swallowed ones included, but a glued identifier whose body is
// not opaque; overlapping tokens mask as one span
func maskPrefixes(text string, with func(string) string, p *prefixes) string {
	o := textRunes(text)
	var spans []span
	p.swallowed(p.glued, o, func(m *regexp2.Match) bool {
		end := m.RuneIndex + m.RuneLength
		if !gluedIdentifier(o.r, m.RuneIndex, o.slice(m.RuneIndex, end)) {
			spans = append(spans, span{m.RuneIndex, end, true})
		}
		return true
	})
	if len(spans) == 0 {
		return text
	}
	var b strings.Builder
	pos := 0
	for _, s := range union(spans) {
		b.WriteString(o.slice(pos, s.start))
		b.WriteString(with(o.slice(s.start, s.end)))
		pos = s.end
	}
	b.WriteString(o.slice(pos, len(o.r)))
	return b.String()
}
