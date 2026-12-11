package sessions

import (
	"database/sql/driver"
	"slices"
	"strings"
	"sync"

	"modernc.org/sqlite"
)

// bigramFunction is the SQLite scalar function name used by the CJK bigram index.
const bigramFunction = "cjk_bigrams"

// bigramRanges covers CJK Unicode ranges tokenized into bigrams (Hangul, unified ideographs, hiragana, and katakana).
var bigramRanges = [][2]rune{{0xAC00, 0xD7A3}, {0x1100, 0x11FF}, {0x3130, 0x318F}, {0xA960, 0xA97F}, {0xD7B0, 0xD7FF}, {0x4E00, 0x9FFF},
	{0x3400, 0x4DBF}, {0xF900, 0xFAFF}, {0x20000, 0x2FA1F}, {0x3040, 0x309F}, {0x30A0, 0x30FF}, {0x31F0, 0x31FF}}

func paired(r rune) bool {
	return slices.ContainsFunc(bigramRanges, func(span [2]rune) bool { return span[0] <= r && r <= span[1] })
}

// bigrams expands CJK runs into space-delimited overlapping bigrams (or a single character for length 1) so SQLite word tokenization
// indexes multi-character CJK sequences (for example, 東京都 becomes 東京 京都), leaving non-CJK text unchanged.
func bigrams(text string) string {
	if !strings.ContainsFunc(text, paired) {
		return text
	}
	var out strings.Builder
	var run []rune
	flush := func() {
		switch len(run) {
		case 0:
			return
		case 1:
			out.WriteByte(' ')
			out.WriteString(string(run))
			out.WriteByte(' ')
		default:
			for i := 0; i+1 < len(run); i++ {
				out.WriteByte(' ')
				out.WriteString(string(run[i : i+2]))
			}
			out.WriteByte(' ')
		}
		run = run[:0]
	}
	for _, r := range text {
		if paired(r) {
			run = append(run, r)
			continue
		}
		flush()
		out.WriteRune(r)
	}
	flush()
	return out.String()
}

// lone reports whether query contains any isolated single CJK character run that bigram matching cannot match inside longer runs.
func lone(query string) bool {
	run := 0
	for _, r := range query + " " {
		if paired(r) {
			run++
			continue
		}
		if run == 1 {
			return true
		}
		run = 0
	}
	return false
}

// bigramQuery rewrites non-operator query terms as quoted bigram phrase tokens, stripping existing quotes so adjacent bigrams stay contiguous.
func bigramQuery(query string) string {
	var words []string
	for _, word := range strings.Fields(query) {
		if slices.Contains(operators, strings.ToUpper(word)) {
			words = append(words, word)
			continue
		}
		if pairs := strings.Fields(bigrams(strings.ReplaceAll(word, `"`, " "))); len(pairs) > 0 {
			words = append(words, `"`+strings.Join(pairs, " ")+`"`)
		}
	}
	return strings.Join(words, " ")
}

// registerBigrams registers cjk_bigrams once with the SQLite driver before connections open.
var registerBigrams = sync.OnceValue(func() error {
	return sqlite.RegisterDeterministicScalarFunction(bigramFunction, 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		switch text := args[0].(type) {
		case string:
			return bigrams(text), nil
		case []byte:
			return bigrams(string(text)), nil
		}
		return args[0], nil
	})
})
