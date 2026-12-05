package tokenizers

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

type decoder func(tokens []string) ([]string, error)

// invalidLen returns the length of the longest run at the head of b that does not begin a valid encoding.
func invalidLen(b []byte) int {
	need, lo, hi := 0, byte(0x80), byte(0xBF)
	switch c := b[0]; {
	case c >= 0xC2 && c <= 0xDF:
		need = 1
	case c == 0xE0:
		need, lo = 2, 0xA0
	case c == 0xED:
		need, hi = 2, 0x9F
	case c >= 0xE1 && c <= 0xEF:
		need = 2
	case c == 0xF0:
		need, lo = 3, 0x90
	case c == 0xF4:
		need, hi = 3, 0x8F
	case c >= 0xF1 && c <= 0xF3:
		need = 3
	}
	n := 1
	for n <= need && n < len(b) && b[n] >= lo && b[n] <= hi {
		n++
		lo, hi = 0x80, 0xBF
	}
	return n
}

// lossyUTF8 returns the bytes as text, with one replacement character for each run that does not begin a valid encoding, like Rust's
// from_utf8_lossy.
func lossyUTF8(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var out strings.Builder
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		if r != utf8.RuneError || size > 1 {
			out.Write(b[:size])
			b = b[size:]
			continue
		}
		out.WriteString("�")
		b = b[invalidLen(b):]
	}
	return out.String()
}

func byteLevelDecoder(tokens []string) ([]string, error) {
	var raw []byte
	for _, token := range tokens {
		start := len(raw)
		for _, r := range token {
			b, ok := runeBytes[r]
			if !ok {
				raw = append(raw[:start], token...)
				break
			}
			raw = append(raw, b)
		}
	}
	return []string{lossyUTF8(raw)}, nil
}

// Text with the spaces tokenization left before punctuation and English contractions taken out
func cleanText(s string) string {
	for _, pair := range [][2]string{{" .", "."}, {" ?", "?"}, {" !", "!"}, {" ,", ","}, {" ' ", "'"}, {" n't", "n't"}, {" 'm", "'m"},
		{" do not", " don't"}, {" 's", "'s"}, {" 've", "'ve"}, {" 're", "'re"}} {
		s = strings.ReplaceAll(s, pair[0], pair[1])
	}
	return s
}

func byteFallbackDecoder(tokens []string) ([]string, error) {
	var out []string
	var pending []byte
	flush := func() {
		if len(pending) == 0 {
			return
		}
		if utf8.Valid(pending) {
			out = append(out, string(pending))
		} else {
			for range pending {
				out = append(out, "�")
			}
		}
		pending = pending[:0]
	}
	for _, token := range tokens {
		if len(token) == 6 && strings.HasPrefix(token, "<0x") && token[5] == '>' {
			if b, err := strconv.ParseUint(token[3:5], 16, 8); err == nil {
				pending = append(pending, byte(b))
				continue
			}
		}
		flush()
		out = append(out, token)
	}
	flush()
	return out, nil
}

func (p parser) decoder(raw json.RawMessage) (decoder, error) {
	if isNull(raw) {
		return nil, nil
	}
	kind, f, err := component(raw)
	if err != nil {
		return nil, err
	}
	each := func(change func(i int, token string) string) decoder {
		return func(tokens []string) ([]string, error) {
			out := make([]string, len(tokens))
			for i, token := range tokens {
				out[i] = change(i, token)
			}
			return out, nil
		}
	}
	switch kind {
	case "BPEDecoder":
		suffix := "</w>"
		if err := field(f, "suffix", &suffix); err != nil {
			return nil, err
		}
		return func(tokens []string) ([]string, error) {
			out := make([]string, len(tokens))
			for i, token := range tokens {
				replacement := " "
				if i == len(tokens)-1 {
					replacement = ""
				}
				out[i] = strings.ReplaceAll(token, suffix, replacement)
			}
			return out, nil
		}, nil
	case "ByteLevel":
		return byteLevelDecoder, nil
	case "ByteFallback":
		return byteFallbackDecoder, nil
	case "Fuse":
		return func(tokens []string) ([]string, error) { return []string{strings.Join(tokens, "")}, nil }, nil
	case "WordPiece":
		prefix, clean := "##", true
		if err := firstErr(field(f, "prefix", &prefix), field(f, "cleanup", &clean)); err != nil {
			return nil, err
		}
		return each(func(i int, token string) string {
			if i != 0 {
				if rest, ok := strings.CutPrefix(token, prefix); ok {
					token = rest
				} else {
					token = " " + token
				}
			}
			if clean {
				token = cleanText(token)
			}
			return token
		}), nil
	case "Metaspace":
		replacement, err := replacementOf(f)
		if err != nil {
			return nil, err
		}
		scheme, err := metaspaceScheme(f)
		if err != nil {
			return nil, err
		}
		return each(func(i int, token string) string {
			return strings.Map(func(r rune) rune {
				switch {
				case r != replacement:
					return r
				case i == 0 && scheme != prependNever:
					return -1
				}
				return ' '
			}, token)
		}), nil
	case "CTC":
		pad, delimiter, clean := "<pad>", "|", true
		if err := firstErr(field(f, "pad_token", &pad), field(f, "word_delimiter_token", &delimiter), field(f, "cleanup", &clean)); err != nil {
			return nil, err
		}
		return func(tokens []string) ([]string, error) {
			var out []string
			for i, token := range tokens {
				if i > 0 && token == tokens[i-1] {
					continue
				}
				token = strings.ReplaceAll(token, pad, "")
				if clean {
					token = strings.ReplaceAll(cleanText(token), delimiter, " ")
				}
				if token != "" {
					out = append(out, token)
				}
			}
			return out, nil
		}, nil
	case "Replace":
		var content string
		if err := field(f, "content", &content); err != nil {
			return nil, err
		}
		found, err := p.pattern(f["pattern"])
		if err != nil {
			return nil, err
		}
		return func(tokens []string) ([]string, error) {
			out := make([]string, len(tokens))
			for i, token := range tokens {
				replaced, err := newText(token).replace(found, content)
				if err != nil {
					return nil, err
				}
				out[i] = replaced.s
			}
			return out, nil
		}, nil
	case "Strip":
		content, start, stop := " ", 0, 0
		if err := firstErr(field(f, "content", &content), field(f, "start", &start), field(f, "stop", &stop)); err != nil {
			return nil, err
		}
		cut, size := utf8.DecodeRuneInString(content)
		if size != len(content) || size == 0 {
			return nil, fmt.Errorf("tokenizers: Strip content %q is not one character", content)
		}
		return each(func(_ int, token string) string {
			runes := []rune(token)
			a, b := 0, len(runes)
			for a < start && a < len(runes) && runes[a] == cut {
				a++
			}
			for b > len(runes)-stop && b > a && runes[b-1] == cut {
				b--
			}
			return string(runes[a:b])
		}), nil
	case "Sequence":
		parts, err := sequenceOf(f["decoders"], p.decoder)
		if err != nil {
			return nil, err
		}
		return func(tokens []string) ([]string, error) {
			var err error
			for _, part := range parts {
				if part == nil {
					continue
				}
				if tokens, err = part(tokens); err != nil {
					return nil, err
				}
			}
			return tokens, nil
		}, nil
	}
	return nil, fmt.Errorf("tokenizers: decoder %q is not one the format defines", kind)
}
