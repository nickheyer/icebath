package redact

import (
	"cmp"
	"slices"
	"sort"
	"strings"

	"github.com/dlclark/regexp2/v2"
)

// Noise-split token redaction: matches vendor tokens interrupted by control/zero-width characters or ANSI color sequences
// against a noise-stripped shadow copy of the text, then masks the mapped spans in the original text.

// control reports whether r is a control or zero-width rune that can split a token invisibly.
func control(r rune) bool {
	return r <= 0x1f || r == 0x7f || r >= 0x200b && r <= 0x200f || r >= 0x2028 && r <= 0x202f || r == 0x2060 || r == 0xfeff
}

// bodyRune reports whether r can appear inside a built-in vendor token body (excluding '=', which ends KEY=value names).
func bodyRune(r rune) bool {
	return r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || strings.ContainsRune("_-.+/", r)
}

// escapeAt returns the rune length of a complete terminal escape sequence at r[i] (7/8-bit CSI, nF, SS2/SS3, or ESC 7/8/=/ >/M),
// or 0 if none. Orphan ESCs and unterminated string sequences (OSC/DCS) are skipped to avoid swallowing live text.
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

// shadow maps a noise-stripped rune sequence back to the original runes.
type shadow struct {
	// Noise-stripped text.
	*runes
	// Per-rune mask indicating noise in the original text.
	noise []bool
	// Original rune index for each rune in the shadow.
	orig []int
}

// shade strips terminal escape sequences and control characters from text.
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

// span represents the matched runes from start up to, not including, end. Plain marks contiguous matches left to the contiguous pass
// unless overlapped.
type span struct {
	start, end int
	plain      bool
}

// union sorts and merges overlapping spans. A merged span is plain only if all merged spans are plain.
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

// swallowed yields each left-to-right match of re in s plus any match starting inside it that extends past its end,
// scanning in linear time.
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
				// First match starting at or after end is the next top-level match.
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

// maskSplit masks tokens split by control/escape noise using with, stripping noise from the masked value.
// Combines plain and glued candidates (merging overlaps and plain glued spans that intersect split spans).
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
		if !p.gluedIdentifier(o.r, m.RuneIndex, o.slice(m.RuneIndex, end)) {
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

// candidates appends original-text spans for shadow matches of re, filtering non-opaque glued identifiers,
// preventing merges across line breaks when line 1 already contains a clean token, and rejecting non-body runes or KEY= prefixes.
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
			if p.gluedIdentifier(sh.r, bodyStart, field.String()) {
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

// maskPrefixes masks all non-skipped glued matches (including swallowed overlaps) using with, merging overlapping spans.
func maskPrefixes(text string, with func(string) string, p *prefixes) string {
	o := textRunes(text)
	var spans []span
	p.swallowed(p.glued, o, func(m *regexp2.Match) bool {
		end := m.RuneIndex + m.RuneLength
		if !p.gluedIdentifier(o.r, m.RuneIndex, o.slice(m.RuneIndex, end)) {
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
