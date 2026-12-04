package sessions

import (
	"database/sql/driver"
	"slices"
	"strings"
	"sync"

	"modernc.org/sqlite"
)

// SQL function of the store that splits text as the bigram index holds it
const bigramFunction = "cjk_bigrams"

// Letters the bigram index splits into overlapping pairs, alpha's: Hangul syllables and jamo, unified ideographs with their extensions and
// compatibility forms, hiragana and katakana with its phonetic extensions
var bigramRanges = [][2]rune{{0xAC00, 0xD7A3}, {0x1100, 0x11FF}, {0x3130, 0x318F}, {0xA960, 0xA97F}, {0xD7B0, 0xD7FF}, {0x4E00, 0x9FFF},
	{0x3400, 0x4DBF}, {0xF900, 0xFAFF}, {0x20000, 0x2FA1F}, {0x3040, 0x309F}, {0x30A0, 0x30FF}, {0x31F0, 0x31FF}}

func paired(r rune) bool {
	return slices.ContainsFunc(bigramRanges, func(span [2]rune) bool { return span[0] <= r && r <= span[1] })
}

// Text as the bigram index holds it: every run of Chinese, Japanese or Korean letters said as its overlapping pairs, a run of one letter as
// that letter, each apart from the text around it, so the word tokenizer finds 東京都 as 東京 and 京都. All other text as it is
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
			out.WriteString(" " + string(run) + " ")
		default:
			for i := 0; i+1 < len(run); i++ {
				out.WriteString(" " + string(run[i:i+2]))
			}
			out.WriteString(" ")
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

// Whether a word of the query holds a run of one Chinese, Japanese or Korean letter, which the pairs of the bigram index can't find inside a
// longer run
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

// Query as the bigram index takes it: each word but the operators a quoted phrase of its pairs, which match only where they follow one
// another as in the word. The quotes of a phrase typed are let go, each of its words then matched alone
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

// The SQL function of the bigram index, made known to the driver once before the store opens a connection, so every connection, the views
// and triggers of the index and the shape read from its statements have it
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
