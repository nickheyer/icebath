package tokenizers

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/tokenizers/pattern"
)

// One split of the input, fixed once it is an added token with its id
type piece struct {
	text
	id      int
	fixed   bool
	special bool
}

type preTokenizer func([]piece) ([]piece, error)

// Every open piece replaced by the non-empty texts f cuts it into
func splitPieces(pieces []piece, f func(text) ([]text, error)) ([]piece, error) {
	out := make([]piece, 0, len(pieces))
	for _, p := range pieces {
		if p.fixed {
			out = append(out, p)
			continue
		}
		parts, err := f(p.text)
		if err != nil {
			return nil, err
		}
		for _, part := range parts {
			if part.s != "" {
				out = append(out, piece{text: part})
			}
		}
	}
	return out, nil
}

func splitter(p finder, invert bool, how behavior) preTokenizer {
	return func(pieces []piece) ([]piece, error) {
		return splitPieces(pieces, func(t text) ([]text, error) { return t.split(p, invert, how) })
	}
}

func chainPreTokenizers(parts []preTokenizer) preTokenizer {
	return func(pieces []piece) ([]piece, error) {
		var err error
		for _, part := range parts {
			if part == nil {
				continue
			}
			if pieces, err = part(pieces); err != nil {
				return nil, err
			}
		}
		return pieces, nil
	}
}

// Runs of word runes and runs of runes that are neither word nor whitespace, as the pattern \w+|[^\w\s]+ cuts them
func whitespace(t text) ([]text, error) {
	var out []text
	start, kind := 0, 0
	flush := func(end int) {
		if kind != 0 {
			out = append(out, t.slice(start, end))
		}
	}
	for i, r := range t.s {
		now := 2
		switch {
		case isWord(r):
			now = 1
		case isSpace(r):
			now = 0
		}
		if now != kind {
			flush(i)
			start, kind = i, now
		}
	}
	flush(len(t.s))
	return out, nil
}

// ByteLevelSplit is the regular expression that the tokenizer.json format's ByteLevel pre-tokenizer cuts text by when it uses its regex.
const ByteLevelSplit = `'s|'t|'re|'ve|'m|'ll|'d| ?\p{L}+| ?\p{N}+| ?[^\s\p{L}\p{N}]+|\s+(?!\S)|\s+`

// The ByteLevel pre-tokenizer in tokenizer.json 1.0: a space put first where asked, ByteLevelSplit where asked, each byte as its byte
// level character
func byteLevelPre(prefixSpace, useRegex bool) (preTokenizer, error) {
	re, err := compileRegex(ByteLevelSplit, pattern.Oniguruma)
	if err != nil {
		return nil, err
	}
	return func(pieces []piece) ([]piece, error) {
		return splitPieces(pieces, func(t text) ([]text, error) {
			if prefixSpace && !strings.HasPrefix(t.s, " ") {
				t = t.prepend(" ")
			}
			parts := []text{t}
			if useRegex {
				var err error
				if parts, err = t.split(re, false, isolated); err != nil {
					return nil, err
				}
			}
			for i := range parts {
				parts[i] = parts[i].byteLevel()
			}
			return parts, nil
		})
	}, nil
}

// The Metaspace pre-tokenizer of tokenizer.json 1.0: spaces become the replacement, which the scheme puts first, and the text is cut
// before each replacement when it splits
func metaspacePre(replacement rune, scheme prepend, split bool) preTokenizer {
	mark := string(replacement)
	return func(pieces []piece) ([]piece, error) {
		return splitPieces(pieces, func(t text) ([]text, error) {
			t = t.mapRunes(func(r rune) string {
				if r == ' ' {
					return mark
				}
				return string(r)
			})
			if !strings.HasPrefix(t.s, mark) && (scheme == prependAlways || scheme == prependFirst && t.origin() == 0) {
				t = t.prepend(mark)
			}
			if !split {
				return []text{t}, nil
			}
			return t.split(runePattern(func(r rune) bool { return r == replacement }), false, mergedWithNext)
		})
	}
}

// The prepend scheme of a 1.0 Metaspace: "always" when it names none, add_prefix_space false meaning "never" only beside it
func metaspaceScheme(f map[string]json.RawMessage) (prepend, error) {
	scheme := "always"
	var prefixSpace *bool
	if err := firstErr(field(f, "prepend_scheme", &scheme), field(f, "add_prefix_space", &prefixSpace)); err != nil {
		return 0, err
	}
	if isNull(f["prepend_scheme"]) && prefixSpace != nil && !*prefixSpace {
		scheme = "never"
	}
	return prependOf(scheme)
}

// The Unicode script of a rune as the format reads it: kana counted as Han, a space as no script
func scriptOf(r rune, hint string) string {
	switch {
	case r == 0x30FC:
		return "Han"
	case r == ' ':
		return ""
	}
	name := "Common"
	if table, ok := unicode.Scripts[hint]; ok && unicode.Is(table, r) {
		name = hint
	} else {
		for candidate, table := range unicode.Scripts {
			if unicode.Is(table, r) {
				name = candidate
				break
			}
		}
	}
	if name == "Hiragana" || name == "Katakana" {
		return "Han"
	}
	return name
}

// Cuts wherever the script changes, a space joining either side. What comes before the first rune of a script is left out
func unicodeScripts(t text) ([]text, error) {
	var cuts []int
	last, seen, hint := "", false, "Latin"
	for i, r := range t.s {
		script := scriptOf(r, hint)
		if script == "" {
			continue
		}
		hint = script
		if !seen || last != script {
			cuts = append(cuts, i)
		}
		last, seen = script, true
	}
	if len(cuts) == 0 {
		return nil, nil
	}
	cuts = append(cuts, len(t.s))
	out := make([]text, 0, len(cuts))
	for i := 0; i+1 < len(cuts); i++ {
		out = append(out, t.slice(cuts[i], cuts[i+1]))
	}
	return out, nil
}

// Pieces of length runes each, the last one shorter
func fixedLength(length int) preTokenizer {
	return func(pieces []piece) ([]piece, error) {
		return splitPieces(pieces, func(t text) ([]text, error) {
			var out []text
			start, count := 0, 0
			for i := range t.s {
				if count == length {
					out = append(out, t.slice(start, i))
					start, count = i, 0
				}
				count++
			}
			return append(out, t.slice(start, len(t.s))), nil
		})
	}
}

func (p parser) preTokenizer(raw json.RawMessage) (preTokenizer, error) {
	if isNull(raw) {
		return nil, nil
	}
	kind, f, err := component(raw)
	if err != nil {
		return nil, err
	}
	switch kind {
	case "BertPreTokenizer":
		return chainPreTokenizers([]preTokenizer{splitter(runePattern(isSpace), false, removed), splitter(runePattern(isPunct), false, isolated)}), nil
	case "ByteLevel":
		prefixSpace, useRegex := true, true
		if err := firstErr(field(f, "add_prefix_space", &prefixSpace), field(f, "use_regex", &useRegex)); err != nil {
			return nil, err
		}
		return byteLevelPre(prefixSpace, useRegex)
	case "CharDelimiterSplit":
		var delimiter string
		if err := field(f, "delimiter", &delimiter); err != nil {
			return nil, err
		}
		d, size := utf8.DecodeRuneInString(delimiter)
		if size != len(delimiter) || size == 0 {
			return nil, fmt.Errorf("tokenizers: delimiter %q is not one character", delimiter)
		}
		return splitter(runePattern(func(r rune) bool { return r == d }), false, removed), nil
	case "Digits":
		individual := false
		if err := field(f, "individual_digits", &individual); err != nil {
			return nil, err
		}
		if individual {
			return splitter(runePattern(unicode.IsNumber), false, isolated), nil
		}
		return splitter(runePattern(unicode.IsNumber), false, contiguous), nil
	case "FixedLength":
		length := 5
		if err := field(f, "length", &length); err != nil {
			return nil, err
		}
		if length < 1 {
			return nil, fmt.Errorf("tokenizers: FixedLength of %d characters", length)
		}
		return fixedLength(length), nil
	case "Metaspace":
		replacement, err := replacementOf(f)
		if err != nil {
			return nil, err
		}
		scheme, err := metaspaceScheme(f)
		if err != nil {
			return nil, err
		}
		split := true
		if err := field(f, "split", &split); err != nil {
			return nil, err
		}
		return metaspacePre(replacement, scheme, split), nil
	case "Punctuation":
		name := "Isolated"
		if err := field(f, "behavior", &name); err != nil {
			return nil, err
		}
		how, err := behaviorOf(name)
		if err != nil {
			return nil, err
		}
		return splitter(runePattern(isPunct), false, how), nil
	case "Sequence":
		parts, err := sequenceOf(f["pretokenizers"], p.preTokenizer)
		if err != nil {
			return nil, err
		}
		return chainPreTokenizers(parts), nil
	case "Split":
		name, invert := "Isolated", false
		if err := firstErr(field(f, "behavior", &name), field(f, "invert", &invert)); err != nil {
			return nil, err
		}
		how, err := behaviorOf(name)
		if err != nil {
			return nil, err
		}
		found, err := p.pattern(f["pattern"])
		if err != nil {
			return nil, err
		}
		return splitter(found, invert, how), nil
	case "UnicodeScripts":
		return func(pieces []piece) ([]piece, error) { return splitPieces(pieces, unicodeScripts) }, nil
	case "Whitespace":
		return func(pieces []piece) ([]piece, error) { return splitPieces(pieces, whitespace) }, nil
	case "WhitespaceSplit":
		return splitter(runePattern(isSpace), false, removed), nil
	}
	return nil, fmt.Errorf("tokenizers: pre-tokenizer %q is not one the format defines", kind)
}
