package tokenizers

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rivo/uniseg"
	"golang.org/x/text/unicode/norm"

	"github.com/nickheyer/icebath/v2/pkg/tokenizers/pattern"
)

type normalizer func(text) (text, error)

// The type name of a tokenizer.json component and its fields
func component(raw json.RawMessage) (string, map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return "", nil, fmt.Errorf("tokenizers: a component is not an object: %w", err)
	}
	var kind string
	if err := json.Unmarshal(fields["type"], &kind); err != nil {
		return "", nil, fmt.Errorf("tokenizers: a component without a type, with the fields %s", strings.Join(slices.Sorted(maps.Keys(fields)), ", "))
	}
	return kind, fields, nil
}

func isNull(raw json.RawMessage) bool { return len(raw) == 0 || string(raw) == "null" }

// A field decoded into v, left as it is when the field is absent or null
func field(fields map[string]json.RawMessage, name string, v any) error {
	if isNull(fields[name]) {
		return nil
	}
	if err := json.Unmarshal(fields[name], v); err != nil {
		return fmt.Errorf("tokenizers: field %s: %w", name, err)
	}
	return nil
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// Reads the components of one tokenizer.json, whose version decides the syntax of its regular expressions: Oniguruma's in a 1.0 file,
// Rust's in a 2.0 one
type parser struct {
	dialect pattern.Dialect
}

// A pattern field: a literal under String, a regular expression under Regex
func (p parser) pattern(raw json.RawMessage) (finder, error) {
	var spelled struct {
		String *string
		Regex  *string
	}
	if err := json.Unmarshal(raw, &spelled); err != nil {
		return nil, fmt.Errorf("tokenizers: pattern %s: %w", raw, err)
	}
	switch {
	case spelled.Regex != nil:
		return compileRegex(*spelled.Regex, p.dialect)
	case spelled.String != nil:
		return literalPattern(*spelled.String), nil
	}
	return nil, fmt.Errorf("tokenizers: pattern %s is neither String nor Regex", raw)
}

func sequenceOf[T any](raw json.RawMessage, parse func(json.RawMessage) (T, error)) ([]T, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("tokenizers: a sequence is not a list: %w", err)
	}
	out := make([]T, 0, len(items))
	for _, item := range items {
		part, err := parse(item)
		if err != nil {
			return nil, err
		}
		out = append(out, part)
	}
	return out, nil
}

func isChinese(r rune) bool {
	return r >= 0x4E00 && r <= 0x9FFF || r >= 0x3400 && r <= 0x4DBF || r >= 0x20000 && r <= 0x2A6DF || r >= 0x2A700 && r <= 0x2B73F ||
		r >= 0x2B740 && r <= 0x2B81F || r >= 0x2B920 && r <= 0x2CEAF || r >= 0xF900 && r <= 0xFAFF || r >= 0x2F800 && r <= 0x2FA1F
}

// Whitespace for the BertNormalizer component: tab, line feed and carriage return included
func cleanedSpace(r rune) bool {
	return r == '\t' || r == '\n' || r == '\r' || unicode.IsSpace(r)
}

// Runes that the BertNormalizer component's cleaning removes: NUL, the replacement character, and every rune in the Other categories
// except tab, line feed and carriage return
func cleanedAway(r rune) bool {
	if r == 0 || r == 0xFFFD {
		return true
	}
	if r == '\t' || r == '\n' || r == '\r' {
		return false
	}
	return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Co, unicode.Cs) || !unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P,
		unicode.S, unicode.Z, unicode.C)
}

func cleaningNormalizer(clean, chinese, strip, lowercase bool) normalizer {
	return func(t text) (text, error) {
		if clean || chinese {
			t = t.mapRunes(func(r rune) string {
				switch {
				case clean && cleanedAway(r):
					return ""
				case clean && cleanedSpace(r):
					r = ' '
				}
				if chinese && isChinese(r) {
					return " " + string(r) + " "
				}
				return string(r)
			})
		}
		if strip {
			t = t.normalForm(norm.NFD).filter(func(r rune) bool { return !nonspacing(r) })
		}
		if lowercase {
			t = t.lower()
		}
		return t, nil
	}
}

// Text without the whitespace at its left or right end
func stripSpace(t text, left, right bool) text {
	a, b := 0, len(t.s)
	if left {
		for a < b {
			r, w := utf8.DecodeRuneInString(t.s[a:])
			if !unicode.IsSpace(r) {
				break
			}
			a += w
		}
	}
	if right {
		for b > a {
			r, w := utf8.DecodeLastRuneInString(t.s[:b])
			if !unicode.IsSpace(r) {
				break
			}
			b -= w
		}
	}
	return t.slice(a, b)
}

func nmt(t text) (text, error) {
	return t.mapRunes(func(r rune) string {
		switch {
		case r >= 1 && r <= 8 || r == 0xB || r >= 0xE && r <= 0x1F || r == 0x7F || r == 0x8F || r == 0x9F:
			return ""
		case r == 0x9, r == 0xA, r == 0xC, r == 0xD, r == 0x1680, r >= 0x200B && r <= 0x200F, r == 0x2028, r == 0x2029, r == 0x2581,
			r == 0xFEFF, r == 0xFFFD:
			return " "
		}
		return string(r)
	}), nil
}

// A SentencePiece precompiled character map: a double array trie over replacement strings
type charsMap struct {
	trie []uint32
	text []byte
}

func newCharsMap(blob []byte) (*charsMap, error) {
	if len(blob) < 4 {
		return nil, fmt.Errorf("tokenizers: precompiled character map of %d bytes", len(blob))
	}
	size := int(binary.LittleEndian.Uint32(blob))
	if size%4 != 0 || 4+size > len(blob) {
		return nil, fmt.Errorf("tokenizers: precompiled character map declares a trie of %d bytes in %d", size, len(blob))
	}
	m := &charsMap{trie: make([]uint32, size/4), text: blob[4+size:]}
	for i := range m.trie {
		m.trie[i] = binary.LittleEndian.Uint32(blob[4+4*i:])
	}
	return m, nil
}

// Replacement of the shortest map key that begins the chunk, as spm_precompiled's transform finds it
func (m *charsMap) transform(chunk string) (string, bool) {
	if len(m.trie) == 0 {
		return "", false
	}
	offset := func(u uint32) uint32 { return (u >> 10) << ((u & (1 << 9)) >> 6) }
	pos := offset(m.trie[0])
	for i := 0; i < len(chunk); i++ {
		c := uint32(chunk[i])
		pos ^= c
		if int(pos) >= len(m.trie) {
			return "", false
		}
		unit := m.trie[pos]
		if unit&(1<<31|0xFF) != c {
			return "", false
		}
		pos ^= offset(unit)
		if (unit>>8)&1 == 1 && int(pos) < len(m.trie) {
			start := int(m.trie[pos] & (1<<31 - 1))
			if start > len(m.text) {
				return "", false
			}
			end := start
			for end < len(m.text) && m.text[end] != 0 {
				end++
			}
			return string(m.text[start:end]), true
		}
	}
	return "", false
}

// Applies the map to each grapheme cluster under six bytes, otherwise to each of its runes
func (m *charsMap) normalize(t text) (text, error) {
	var w builder
	rest, state, at := t.s, -1, 0
	for rest != "" {
		var cluster string
		cluster, rest, _, state = uniseg.FirstGraphemeClusterInString(rest, state)
		if len(cluster) < 6 {
			if repl, ok := m.transform(cluster); ok {
				w.add(repl, t.spanOf(at, at+len(cluster)))
				at += len(cluster)
				continue
			}
		}
		for i, r := range cluster {
			size := utf8.RuneLen(r)
			if repl, ok := m.transform(cluster[i : i+size]); ok {
				w.add(repl, t.spanOf(at+i, at+i+size))
			} else {
				w.keep(t, at+i, at+i+size)
			}
		}
		at += len(cluster)
	}
	return w.done(), nil
}

// Where a Metaspace writes its delimiter at the start of a text with no leading space
type prepend int

const (
	prependAlways prepend = iota
	prependFirst
	prependNever
)

func prependOf(scheme string) (prepend, error) {
	switch scheme {
	case "always":
		return prependAlways, nil
	case "first":
		return prependFirst, nil
	case "never":
		return prependNever, nil
	}
	return 0, fmt.Errorf("tokenizers: Metaspace prepend scheme %q is not always, first or never", scheme)
}

// The delimiter written where words start, as MetaspaceNormalizer writes it: spaces become the delimiter, and with drop whitespace every
// whitespace run goes and each word keeps the one delimiter the scheme writes
func metaspaceNormalizer(delimiter rune, scheme prepend, drop bool) normalizer {
	mark := string(delimiter)
	return func(t text) (text, error) {
		if t.s == "" {
			return t, nil
		}
		var w builder
		if drop {
			opens := t.origin() == 0 && !unicode.IsSpace(firstRune(t.s))
			for at := 0; at < len(t.s); {
				r, size := utf8.DecodeRuneInString(t.s[at:])
				if unicode.IsSpace(r) {
					at += size
					continue
				}
				end := at
				for end < len(t.s) {
					r, size := utf8.DecodeRuneInString(t.s[end:])
					if unicode.IsSpace(r) {
						break
					}
					end += size
				}
				write := scheme == prependAlways || scheme == prependFirst && opens
				if write && !strings.HasPrefix(t.s[at:end], mark) {
					w.add(mark, t.spanOf(at, at+utf8.RuneLen(firstRune(t.s[at:]))))
				}
				opens = false
				w.keep(t, at, end)
				at = end
			}
			return w.done(), nil
		}
		write := scheme == prependAlways || scheme == prependFirst && t.origin() == 0
		if write && !strings.HasPrefix(t.s, " ") && !strings.HasPrefix(t.s, mark) {
			w.add(mark, t.spanOf(0, utf8.RuneLen(firstRune(t.s))))
		}
		for i := 0; i < len(t.s); i++ {
			if t.s[i] == ' ' {
				w.add(mark, t.align[i])
			} else {
				w.keep(t, i, i+1)
			}
		}
		return w.done(), nil
	}
}

func firstRune(s string) rune {
	r, _ := utf8.DecodeRuneInString(s)
	return r
}

// The Metaspace replacement rune of a component, one character
func replacementOf(f map[string]json.RawMessage) (rune, error) {
	replacement := "▁"
	if err := field(f, "replacement", &replacement); err != nil {
		return 0, err
	}
	r, size := utf8.DecodeRuneInString(replacement)
	if size != len(replacement) || size == 0 {
		return 0, fmt.Errorf("tokenizers: Metaspace replacement %q is not one character", replacement)
	}
	return r, nil
}

func (p parser) normalizer(raw json.RawMessage) (normalizer, error) {
	if isNull(raw) {
		return nil, nil
	}
	kind, f, err := component(raw)
	if err != nil {
		return nil, err
	}
	form := func(nf norm.Form) (normalizer, error) {
		return func(t text) (text, error) { return t.normalForm(nf), nil }, nil
	}
	switch kind {
	case "BertNormalizer", "Bert":
		clean, chinese, lowercase := true, true, true
		var strip *bool
		if err := firstErr(field(f, "clean_text", &clean), field(f, "handle_chinese_chars", &chinese), field(f, "lowercase", &lowercase),
			field(f, "strip_accents", &strip)); err != nil {
			return nil, err
		}
		if strip == nil {
			strip = &lowercase
		}
		return cleaningNormalizer(clean, chinese, *strip, lowercase), nil
	case "Strip":
		left, right := true, true
		if err := firstErr(field(f, "strip_left", &left), field(f, "strip_right", &right)); err != nil {
			return nil, err
		}
		return func(t text) (text, error) { return stripSpace(t, left, right), nil }, nil
	case "StripAccents":
		return func(t text) (text, error) { return t.filter(func(r rune) bool { return !combining(r) }), nil }, nil
	case "NFC":
		return form(norm.NFC)
	case "NFD":
		return form(norm.NFD)
	case "NFKC":
		return form(norm.NFKC)
	case "NFKD":
		return form(norm.NFKD)
	case "Lowercase":
		return func(t text) (text, error) { return t.lower(), nil }, nil
	case "Nmt":
		return nmt, nil
	case "ByteLevel":
		return func(t text) (text, error) { return t.byteLevel(), nil }, nil
	case "Prepend":
		var prefix string
		if err := field(f, "prepend", &prefix); err != nil {
			return nil, err
		}
		return func(t text) (text, error) { return t.prepend(prefix), nil }, nil
	case "Replace":
		var content string
		if err := field(f, "content", &content); err != nil {
			return nil, err
		}
		found, err := p.pattern(f["pattern"])
		if err != nil {
			return nil, err
		}
		return func(t text) (text, error) { return t.replace(found, content) }, nil
	case "Precompiled":
		var encoded string
		if err := field(f, "precompiled_charsmap", &encoded); err != nil {
			return nil, err
		}
		if encoded == "" {
			return nil, nil
		}
		blob, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, fmt.Errorf("tokenizers: precompiled character map: %w", err)
		}
		m, err := newCharsMap(blob)
		if err != nil {
			return nil, err
		}
		return m.normalize, nil
	case "MetaspaceNormalizer":
		delimiter, err := replacementOf(f)
		if err != nil {
			return nil, err
		}
		scheme, drop := prependAlways, false
		var spelled any
		if err := firstErr(field(f, "prepend", &spelled), field(f, "drop_whitespace", &drop)); err != nil {
			return nil, err
		}
		switch v := spelled.(type) {
		case bool:
			if !v {
				scheme = prependNever
			}
		case string:
			if scheme, err = prependOf(v); err != nil {
				return nil, err
			}
		}
		return metaspaceNormalizer(delimiter, scheme, drop), nil
	case "Sequence":
		parts, err := sequenceOf(f["normalizers"], p.normalizer)
		if err != nil {
			return nil, err
		}
		return chainNormalizers(parts), nil
	}
	return nil, fmt.Errorf("tokenizers: normalizer %q is not one the format defines", kind)
}

func chainNormalizers(parts []normalizer) normalizer {
	return func(t text) (text, error) {
		var err error
		for _, part := range parts {
			if part == nil {
				continue
			}
			if t, err = part(t); err != nil {
				return t, err
			}
		}
		return t, nil
	}
}
