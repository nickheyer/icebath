package tokenizers

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/pkg/tokenizers/pattern"
)

// cut stores a pre-tokenizer output substring and its input byte span.
type cut struct {
	s    string
	a, b int
}

func cuts(t *testing.T, raw string, input string) []cut {
	t.Helper()
	pre, err := parser{}.preTokenizer([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	pieces, err := pre([]piece{{text: newText(input)}})
	if err != nil {
		t.Fatal(err)
	}
	var out []cut
	for _, p := range pieces {
		at := p.spanOf(0, len(p.s))
		out = append(out, cut{p.s, at.a, at.b})
	}
	return out
}

// Reference pre-tokenizer cases from tk-encode for Whitespace, WhitespaceSplit, BertPreTokenizer, Punctuation, and Digits.
func TestPreTokenizersCutAsTheReferenceDoes(t *testing.T) {
	cases := []struct {
		raw, input string
		want       []cut
	}{
		{`{"type":"Whitespace"}`, "Hey man!", []cut{{"Hey", 0, 3}, {"man", 4, 7}, {"!", 7, 8}}},
		{`{"type":"Whitespace"}`, "How are you doing?", []cut{{"How", 0, 3}, {"are", 4, 7}, {"you", 8, 11}, {"doing", 12, 17}, {"?", 17, 18}}},
		{`{"type":"Whitespace"}`, "\n", nil},
		{`{"type":"WhitespaceSplit"}`, "Hey man!", []cut{{"Hey", 0, 3}, {"man!", 4, 8}}},
		{`{"type":"WhitespaceSplit"}`, "Hey, man, Good?", []cut{{"Hey,", 0, 4}, {"man,", 5, 9}, {"Good?", 10, 15}}},
		{`{"type":"WhitespaceSplit"}`, "   ", nil},
		{`{"type":"BertPreTokenizer"}`, "   Hey friend!     How are you?!?  ", []cut{{"Hey", 3, 6}, {"friend", 7, 13}, {"!", 13, 14}, {"How", 19, 22},
			{"are", 23, 26}, {"you", 27, 30}, {"?", 30, 31}, {"!", 31, 32}, {"?", 32, 33}}},
		{`{"type":"BertPreTokenizer"}`, "a!!b", []cut{{"a", 0, 1}, {"!", 1, 2}, {"!", 2, 3}, {"b", 3, 4}}},
		{`{"type":"BertPreTokenizer"}`, "café résumé", []cut{{"café", 0, 5}, {"résumé", 6, 14}}},
		{`{"type":"Punctuation","behavior":"Isolated"}`, "the-final--countdown", []cut{{"the", 0, 3}, {"-", 3, 4}, {"final", 4, 9}, {"-", 9, 10},
			{"-", 10, 11}, {"countdown", 11, 20}}},
		{`{"type":"Punctuation","behavior":"Removed"}`, "the-final--countdown", []cut{{"the", 0, 3}, {"final", 4, 9}, {"countdown", 11, 20}}},
		{`{"type":"Punctuation","behavior":"Contiguous"}`, "the-final--countdown", []cut{{"the", 0, 3}, {"-", 3, 4}, {"final", 4, 9},
			{"--", 9, 11}, {"countdown", 11, 20}}},
		{`{"type":"Punctuation","behavior":"MergedWithPrevious"}`, "the-final--countdown", []cut{{"the-", 0, 4}, {"final-", 4, 10}, {"-", 10, 11},
			{"countdown", 11, 20}}},
		{`{"type":"Punctuation","behavior":"MergedWithNext"}`, "the-final--countdown", []cut{{"the", 0, 3}, {"-final", 3, 9}, {"-", 9, 10},
			{"-countdown", 10, 20}}},
		{`{"type":"Digits","individual_digits":false}`, "Hey 123 friend!", []cut{{"Hey ", 0, 4}, {"123", 4, 7}, {" friend!", 7, 15}}},
		{`{"type":"Digits","individual_digits":false}`, "123, 456, 789", []cut{{"123", 0, 3}, {", ", 3, 5}, {"456", 5, 8}, {", ", 8, 10},
			{"789", 10, 13}}},
		{`{"type":"Digits","individual_digits":true}`, "Hey 123 friend!", []cut{{"Hey ", 0, 4}, {"1", 4, 5}, {"2", 5, 6}, {"3", 6, 7},
			{" friend!", 7, 15}}},
	}
	for _, tc := range cases {
		if got := cuts(t, tc.raw, tc.input); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s on %q: %v, want %v", tc.raw, tc.input, got, tc.want)
		}
	}
}

// Reference MetaspaceNormalizer cases from tokenizers 0.23.1, where offset is the input's starting byte in the sequence.
func TestMetaspaceNormalizerWritesTheDelimiterWhereTheReleasedCratePutsIt(t *testing.T) {
	cases := []struct {
		scheme string
		drop   bool
		offset int
		input  string
		want   string
	}{
		{"always", false, 0, "aa bb cc", "▁aa▁bb▁cc"},
		{"always", false, 0, " aa bb", "▁aa▁bb"},
		{"always", false, 0, "aa\tbb  cc", "▁aa\tbb▁▁cc"},
		{"always", false, 7, "aa bb cc", "▁aa▁bb▁cc"},
		{"never", false, 0, "aa bb cc", "aa▁bb▁cc"},
		{"never", false, 0, " aa bb", "▁aa▁bb"},
		{"first", false, 0, "aa bb cc", "▁aa▁bb▁cc"},
		{"first", false, 7, "aa bb cc", "aa▁bb▁cc"},
		{"first", false, 0, " aa bb", "▁aa▁bb"},
		{"always", true, 0, "aa bb cc", "▁aa▁bb▁cc"},
		{"always", true, 0, "aa\tbb  cc", "▁aa▁bb▁cc"},
		{"never", true, 0, "aa bb cc", "aabbcc"},
		{"first", true, 0, "aa bb cc", "▁aabbcc"},
		{"first", true, 7, "aa bb cc", "aabbcc"},
		{"first", true, 0, " aa bb", "aabb"},
	}
	for _, tc := range cases {
		raw := fmt.Sprintf(`{"type":"MetaspaceNormalizer","replacement":"▁","prepend":%q,"drop_whitespace":%t}`, tc.scheme, tc.drop)
		n, err := parser{}.normalizer([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		got, err := n(newTextAt(tc.input, tc.offset))
		if err != nil || got.s != tc.want {
			t.Errorf("%s drop=%t offset=%d %q: %q %v, want %q", tc.scheme, tc.drop, tc.offset, tc.input, got.s, err, tc.want)
		}
	}
}

// Reference cases from tk-encode strip_accents.rs and utils.rs (Lowercase).
func TestStripAccentsAndLowercase(t *testing.T) {
	strip, err := parser{}.normalizer([]byte(`{"type":"StripAccents"}`))
	if err != nil {
		t.Fatal(err)
	}
	for input, want := range map[string]string{"café": "cafe", "å̧": "a", "café": "café", "a߽b": "a߽b",
		"aᳲb": "ab"} {
		if got, _ := strip(newText(input)); got.s != want {
			t.Errorf("StripAccents %q: %q, want %q", input, got.s, want)
		}
	}
	lower, err := parser{}.normalizer([]byte(`{"type":"Lowercase"}`))
	if err != nil {
		t.Fatal(err)
	}
	for input, want := range map[string]string{"HELLO": "hello", "Hello World": "hello world", "abc": "abc", "": "", "ÀÉ": "àé", "ΟΔΟΣ": "οδοσ"} {
		if got, _ := lower(newText(input)); got.s != want {
			t.Errorf("Lowercase %q: %q, want %q", input, got.s, want)
		}
	}
}

// modelOf parses a tokenizer.json model object for testing.
func modelOf(t *testing.T, raw string) model {
	t.Helper()
	m, byteLevel, err := parseModel([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if byteLevel {
		return byteLevelModel{m}
	}
	return m
}

// byteLevelModel wraps a model to convert words into byte-level characters before tokenization.
type byteLevelModel struct{ model }

func (m byteLevelModel) tokenize(word string) ([]tok, error) {
	return m.model.tokenize(newText(word).byteLevel().s)
}

func ids(t *testing.T, m model, word string) []int {
	t.Helper()
	toks, err := m.tokenize(word)
	if err != nil {
		t.Fatal(err)
	}
	out := []int{}
	for _, tk := range toks {
		out = append(out, tk.id)
	}
	return out
}

const hello = `"vocab":{"h":0,"e":1,"l":2,"o":3,"he":4,"hel":5,"hell":6,"hello":7},"merges":[["h","e"],["he","l"],["hel","l"],["hell","o"]]`

// Reference BPE cases from tk-encode models/bpe/tests.rs.
func TestBPEModelMatchesTheReferenceTests(t *testing.T) {
	plain := modelOf(t, `{"type":"BPE",`+hello+`}`)
	for word, want := range map[string][]int{"hello": {7}, "hell": {6}, "helo": {5, 3}, "oleh": {3, 2, 1, 0}, "hxe": {4}, "": {}} {
		if got := ids(t, plain, word); !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", word, got, want)
		}
	}
	withUnk := `{"type":"BPE","vocab":{"h":0,"e":1,"l":2,"o":3,"he":4,"hel":5,"hell":6,"hello":7,"<unk>":8},` +
		`"merges":[["h","e"],["he","l"],["hel","l"],["hell","o"]],"unk_token":"<unk>"`
	unk := modelOf(t, withUnk+`}`)
	for word, want := range map[string][]int{"hxe": {0, 8, 1}, "xh": {8, 0}, "hxxe": {0, 8, 8, 1}, "xx": {8, 8}} {
		if got := ids(t, unk, word); !slices.Equal(got, want) {
			t.Errorf("unk %q: %v, want %v", word, got, want)
		}
	}
	fused := modelOf(t, withUnk+`,"fuse_unk":true}`)
	for word, want := range map[string][]int{"hxxe": {0, 8, 1}, "xxh": {8, 0}, "xxxx": {8}, "xhx": {8, 0, 8}} {
		if got := ids(t, fused, word); !slices.Equal(got, want) {
			t.Errorf("fused %q: %v, want %v", word, got, want)
		}
	}
	var fallback strings.Builder
	fallback.WriteString(`{"type":"BPE","byte_fallback":true,"merges":[],"vocab":{"h":300,"e":301,"<unk>":400`)
	for b := 0; b < 256; b++ {
		fmt.Fprintf(&fallback, `,"<0x%02X>":%d`, b, b)
	}
	bytesModel := modelOf(t, fallback.String()+`}}`)
	for word, want := range map[string][]int{"hé": {300, 0xC3, 0xA9}, "🤗": {0xF0, 0x9F, 0xA4, 0x97}, "he": {300, 301}} {
		if got := ids(t, bytesModel, word); !slices.Equal(got, want) {
			t.Errorf("byte fallback %q: %v, want %v", word, got, want)
		}
	}
	bytesUnk := modelOf(t, strings.Replace(fallback.String(), `"merges":[]`, `"merges":[],"unk_token":"<unk>"`, 1)+`}}`)
	if got := ids(t, bytesUnk, "é"); !slices.Equal(got, []int{0xC3, 0xA9}) {
		t.Errorf("byte fallback before unk: %v", got)
	}
	ignore := modelOf(t, `{"type":"BPE","ignore_merges":true,`+hello+`}`)
	if got := ids(t, ignore, "hello"); !slices.Equal(got, []int{7}) {
		t.Errorf("ignore_merges hello: %v", got)
	}
	if got := ids(t, ignore, "helo"); !slices.Equal(got, []int{5, 3}) {
		t.Errorf("ignore_merges helo: %v", got)
	}
	affixes := func(prefix, suffix string) model {
		raw := `{"type":"BPE","vocab":{"a":0,"##a":1,"a</w>":2,"<unk>":3},"merges":[],"unk_token":"<unk>","fuse_unk":true`
		if prefix != "" {
			raw += `,"continuing_subword_prefix":"` + prefix + `"`
		}
		if suffix != "" {
			raw += `,"end_of_word_suffix":"` + suffix + `"`
		}
		return modelOf(t, raw+`}`)
	}
	for word, want := range map[string][]int{"xyz": {3}, "xyaxyz": {3, 0, 3}} {
		if got := ids(t, affixes("", "</w>"), word); !slices.Equal(got, want) {
			t.Errorf("suffix %q: %v, want %v", word, got, want)
		}
	}
	for word, want := range map[string][]int{"xyz": {3}, "xyaxyz": {3, 1, 3}} {
		if got := ids(t, affixes("##", ""), word); !slices.Equal(got, want) {
			t.Errorf("prefix %q: %v, want %v", word, got, want)
		}
	}
	single := modelOf(t, `{"type":"BPE","vocab":{"a":0,"b":1,"a</w>":2,"b</w>":3,"##b</w>":4,"ab</w>":5},"merges":[["a","##b</w>"]],`+
		`"continuing_subword_prefix":"##","end_of_word_suffix":"</w>"}`)
	for word, want := range map[string][]int{"a": {2}, "b": {3}, "ab": {5}} {
		if got := ids(t, single, word); !slices.Equal(got, want) {
			t.Errorf("suffix on one character %q: %v, want %v", word, got, want)
		}
	}
}

// byteLevelBPE builds a byte-level BPE model from raw-byte tokens and merges for testing.
func byteLevelBPE(t *testing.T, extra map[string]int, merges [][2]string, more string) model {
	t.Helper()
	project := func(s string) string { return newText(s).byteLevel().s }
	vocab := map[string]int{}
	runes := byteRunes()
	for b := 0; b < 256; b++ {
		vocab[string(runes[b])] = b
	}
	for s, id := range extra {
		vocab[project(s)] = id
	}
	var b strings.Builder
	b.WriteString(`{"type":"BPE","byte_level":true` + more + `,"vocab":{`)
	first := true
	for s, id := range vocab {
		if !first {
			b.WriteString(",")
		}
		first = false
		fmt.Fprintf(&b, "%s:%d", strconv.Quote(s), id)
	}
	b.WriteString(`},"merges":[`)
	for i, m := range merges {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, "[%s,%s]", strconv.Quote(project(m[0])), strconv.Quote(project(m[1])))
	}
	return modelOf(t, b.String()+`]}`)
}

// Reference cases for byte-level merges and ignore_merges on whole words.
func TestByteLevelBPEMergesRawBytes(t *testing.T) {
	m := byteLevelBPE(t, map[string]int{"he": 300, " he": 301}, [][2]string{{"h", "e"}, {" ", "he"}}, "")
	for word, want := range map[string][]int{" he": {301}, "é": {0xC3, 0xA9}, "\x00\x7f": {0x00, 0x7f}, "hé llo": {'h', 0xC3, 0xA9, ' ', 'l', 'l', 'o'}} {
		if got := ids(t, m, word); !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", word, got, want)
		}
	}
	whole := byteLevelBPE(t, map[string]int{" hello": 300}, nil, `,"ignore_merges":true`)
	if got := ids(t, whole, " hello"); !slices.Equal(got, []int{300}) {
		t.Errorf("whole word: %v", got)
	}
	if got := ids(t, whole, "zz"); !slices.Equal(got, []int{'z', 'z'}) {
		t.Errorf("zz: %v", got)
	}
}

// Reference Unigram segmentation cases from tk-encode models/unigram/tests.rs.
func TestUnigramSegmentsAsTheReferenceDoes(t *testing.T) {
	segments := func(m *unigram, word string) []string {
		parts, err := m.segment(word)
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, p := range parts {
			out = append(out, word[p[0]:p[1]])
		}
		return out
	}
	simple, err := newUnigram([]string{"<unk>", "a", "b", "c", "d", "cd", "ab", "abc", "abcd"}, []float64{0, 0, 0, 0, 0, 1, 2, 5, 10}, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := segments(simple, "abcd"); !slices.Equal(got, []string{"abcd"}) {
		t.Errorf("abcd: %v", got)
	}
	m, err := newUnigram([]string{"<unk>", "ab", "cd", "abc", "a", "b", "c", "ABC", "abcdabcd", "q", "r", "qr"},
		[]float64{0, 0, -0.1, -0.2, -0.3, -0.4, -0.5, -0.5, 20, 20.5, 20.5, -0.5}, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	for word, want := range map[string][]string{
		"abc":          {"abc"},
		"AB":           {"AB"},
		"abcd":         {"ab", "cd"},
		"abcc":         {"abc", "c"},
		"xabcabaabcdd": {"x", "abc", "ab", "a", "ab", "cd", "d"},
		"xyz東京":        {"xyz東京"},
		"ABC":          {"ABC"},
		"abABCcd":      {"ab", "ABC", "cd"},
		"ababcdabcdcd": {"ab", "abcdabcd", "cd"},
		"abqrcd":       {"ab", "q", "r", "cd"},
	} {
		if got := segments(m, word); !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", word, got, want)
		}
	}
	fallback, err := newUnigram([]string{"<unk>", "<0xC3>", "<0xA9>"}, []float64{0, -0.01, -0.03}, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(t, fallback, "?é"); len(got) == 0 || got[0] != 0 {
		t.Errorf("byte fallback without a byte for ?: %v", got)
	}
}

// Verifies serdeFloat matches serde_json's double-rounding behavior from tk-serialize vendored.rs.
func TestUnigramScoresAreReadAsSerdeJSONReadsThem(t *testing.T) {
	const literal = "-3.8403830528259277"
	correct, _ := strconv.ParseFloat(literal, 64)
	if got := serdeFloat(literal); got == correct {
		t.Errorf("%s matched standard float64 parsing instead of serde_json rounding", literal)
	}
	for _, simple := range []string{"0", "-1", "2.5", "1e3", "-0.125"} {
		want, _ := strconv.ParseFloat(simple, 64)
		if got := serdeFloat(simple); got != want {
			t.Errorf("%s parsed as %v, want %v", simple, got, want)
		}
	}
}

// Verifies raw and normalized added-token matching with sparse IDs.
func TestAddedTokensAreFoundWhereTheyStart(t *testing.T) {
	a := newAdded()
	if err := a.add([]AddedToken{{ID: 200000, Content: "<|end|>", Special: true}, {ID: 5, Content: "[CLS]", Special: true},
		{ID: 200001, Content: "hello", Normalized: true}}, nil); err != nil {
		t.Fatal(err)
	}
	text := "say hello<|end|>"
	if token, start, end := a.raw.next(text, 0); token == nil || token.ID != 200000 || start != 9 || end != 16 {
		t.Errorf("raw: %v %d %d", token, start, end)
	}
	if token, start, end := a.cooked.next(text, 0); token == nil || token.ID != 200001 || start != 4 || end != 9 {
		t.Errorf("normalized: %v %d %d", token, start, end)
	}
}

// Verifies single_word rejection discards the leftmost-longest span and resumes at its end, matching Hugging Face tokenizers.
func TestAddedSingleWordMatchesHuggingFace(t *testing.T) {
	raw := `{"added_tokens":[` +
		`{"id":10,"content":"ab","single_word":true,"lstrip":false,"rstrip":false,"normalized":false,"special":false},` +
		`{"id":11,"content":"a","single_word":false,"lstrip":false,"rstrip":false,"normalized":false,"special":false}],` +
		`"model":{"type":"BPE","vocab":{"a":0,"b":1,"c":2,"x":3," ":4},"merges":[]}}`
	tok, err := FromJSON([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	for input, want := range map[string][]int{
		"xab":   {3, 0, 1},
		"ab":    {10},
		"ab c":  {10, 4, 2},
		"cab":   {2, 0, 1},
		"ca":    {2, 11},
		"xab a": {3, 0, 1, 4, 11},
	} {
		e, err := tok.Encode(input, Options{})
		if err != nil || !slices.Equal(e.IDs, want) {
			t.Errorf("Encode(%q) = %v (err=%v), want %v", input, e.IDs, err, want)
		}
	}
}

// Verifies BertProcessing and RobertaProcessing template lowering from tk-convert convert.rs.
func TestProcessingComponentsFrameAsTheConverterWritesThem(t *testing.T) {
	doc := func(post string) string {
		return `{"pre_tokenizer":{"type":"Whitespace"},"post_processor":` + post + `,"model":{"type":"WordLevel","vocab":{"[CLS]":0,"[SEP]":1,"a":2,"b":3},"unk_token":"[CLS]"}}`
	}
	typed, err := FromJSON([]byte(doc(`{"type":"BertProcessing","cls":["[CLS]",0],"sep":["[SEP]",1]}`)))
	if err != nil {
		t.Fatal(err)
	}
	e, err := typed.EncodePair("a", "b", Options{Frame: true})
	if err != nil || !slices.Equal(e.IDs, []int{0, 2, 1, 3, 1}) || !slices.Equal(e.TypeIDs, []int{0, 0, 0, 1, 1}) {
		t.Errorf("BertProcessing pair: %v %v %v", e.IDs, e.TypeIDs, err)
	}
	doubled, err := FromJSON([]byte(doc(`{"type":"RobertaProcessing","cls":["[CLS]",0],"sep":["[SEP]",1],"trim_offsets":true,"add_prefix_space":false}`)))
	if err != nil {
		t.Fatal(err)
	}
	e, err = doubled.EncodePair("a", "b", Options{Frame: true})
	if err != nil || !slices.Equal(e.IDs, []int{0, 2, 1, 1, 3, 1}) || !slices.Equal(e.TypeIDs, []int{0, 0, 0, 0, 0, 0}) {
		t.Errorf("RobertaProcessing pair: %v %v %v", e.IDs, e.TypeIDs, err)
	}
	canonical, err := FromJSON([]byte(`{"version":"2.0","pre_tokenizer":{"type":"Whitespace"},"post_processor":{"type":"TemplateProcessing",` +
		`"single":[{"ids":[0]},{"seq":"A"},{"ids":[1]}],"pair":[{"ids":[0]},{"seq":"A"},{"ids":[1]},{"seq":"B","type_id":1},{"ids":[1],"type_id":1}]},` +
		`"model":{"type":"WordLevel","vocab":{"[CLS]":0,"[SEP]":1,"a":2,"b":3},"unk_token":"[CLS]"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if e, err = canonical.Encode("a b", Options{Frame: true}); err != nil || !slices.Equal(e.IDs, []int{0, 2, 3, 1}) {
		t.Errorf("2.0 single: %v %v", e.IDs, err)
	}
	if e, err = canonical.Encode("a b", Options{}); err != nil || !slices.Equal(e.IDs, []int{2, 3}) || !reflect.DeepEqual(e.Offsets, [][2]int{{0, 1}, {2, 3}}) {
		t.Errorf("2.0 single without frame: %v %v %v", e.IDs, e.Offsets, err)
	}
}

// Verifies right and left truncation with stride overlap matching tk-encode utils/truncation.rs.
func TestTruncationKeepsWhatOverflowsWithItsStride(t *testing.T) {
	e := plain([]int{1, 2, 3, 4, 5, 6, 7}, nil)
	if err := e.truncate(3, 1, false); err != nil {
		t.Fatal(err)
	}
	var parts [][]int
	parts = append(parts, e.IDs)
	for _, o := range e.Overflowing {
		parts = append(parts, o.IDs)
	}
	if want := [][]int{{1, 2, 3}, {3, 4, 5}, {5, 6, 7}}; !reflect.DeepEqual(parts, want) {
		t.Errorf("right truncation: %v, want %v", parts, want)
	}
	l := plain([]int{1, 2, 3, 4, 5}, nil)
	if err := l.truncate(2, 0, true); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(l.IDs, []int{4, 5}) || len(l.Overflowing) != 2 || !slices.Equal(l.Overflowing[1].IDs, []int{1}) {
		t.Errorf("left truncation: %v %d", l.IDs, len(l.Overflowing))
	}
}

// Verifies Load prefers tokenizer.json and assigns sequential IDs to config added_tokens_decoder entries.
func TestLoadPrefersTokenizerJSONAndAddsDeclaredTokens(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("tokenizer.json", `{"added_tokens":[{"id":0,"content":"<unk>","special":true}],"pre_tokenizer":{"type":"Whitespace"},
		"post_processor":{"type":"TemplateProcessing","single":[{"Sequence":{"id":"A","type_id":0}},{"SpecialToken":{"id":"<unk>","type_id":0}}],"special_tokens":{"<unk>":{"id":"<unk>","ids":[0],"tokens":["<unk>"]}}},
		"model":{"type":"WordLevel","vocab":{"<unk>":0,"hello":1,"world":2},"unk_token":"<unk>"}}`)
	write("vocab.txt", "ignored\n")
	write("tokenizer_config.json", `{"add_bos_token":true,"bos_token":"<s>","unk_token":null,"added_tokens_decoder":{"7":{"content":"<tool>","special":true}},"additional_special_tokens":["<end>"]}`)
	write("special_tokens_map.json", `{"unk_token":"<never>"}`)
	snapshot, err := Load(Dir(dir))
	if err != nil {
		t.Fatal(err)
	}
	got, err := snapshot.Tokenizer.Encode("hello<tool>world <s> there<end><never>", Options{Specials: true, Frame: true})
	if want := []int{1, 3, 2, 4, 0, 5, 0, 0, 0, 0}; err != nil || !slices.Equal(got.IDs, want) {
		t.Fatalf("got %v %v, want %v", got.IDs, err, want)
	}
}

// Verifies Load reports supported formats when no tokenizer files exist in the snapshot.
func TestLoadNamesTheFormatsWhenASnapshotShipsNone(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tokenizer_config.json"), []byte(`{"tokenizer_class":"TokenizerA"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(Dir(dir)); err == nil || !strings.Contains(err.Error(), Formats) {
		t.Fatalf("error %v", err)
	}
}

// Verifies ReadGGUF parses standard GGUF header metadata.
func TestGGUFHeaderReads(t *testing.T) {
	var b bytes.Buffer
	b.WriteString("GGUF")
	put := func(v any) { _ = binary.Write(&b, binary.LittleEndian, v) }
	str := func(s string) {
		put(uint64(len(s)))
		b.WriteString(s)
	}
	put(uint32(3))
	put(uint64(0))
	put(uint64(4))
	str("general.architecture")
	put(uint32(ggufString))
	str("arch-a")
	str("arch-a.context_length")
	put(uint32(ggufUint32))
	put(uint32(131072))
	str("tokenizer.chat_template")
	put(uint32(ggufString))
	str("{{ messages[0].content }}")
	str("general.base_model.count")
	put(uint32(ggufUint32))
	put(uint32(0))
	g, err := ReadGGUF(&b)
	if err != nil {
		t.Fatal(err)
	}
	if g.Architecture() != "arch-a" || g.ContextLength() != 131072 || g.ChatTemplate() != "{{ messages[0].content }}" {
		t.Errorf("read %+v", g.Meta)
	}
}

// ggufFile builds synthetic GGUF header streams for testing.
type ggufFile struct {
	b     bytes.Buffer
	pairs int
	body  bytes.Buffer
}

func (f *ggufFile) put(v any) { _ = binary.Write(&f.body, binary.LittleEndian, v) }

func (f *ggufFile) str(s string) {
	f.put(uint64(len(s)))
	f.body.WriteString(s)
}

func (f *ggufFile) key(name string, kind uint32) {
	f.pairs++
	f.str(name)
	f.put(kind)
}

func (f *ggufFile) text(name, value string) {
	f.key(name, ggufString)
	f.str(value)
}

func (f *ggufFile) number(name string, value uint32) {
	f.key(name, ggufUint32)
	f.put(value)
}

func (f *ggufFile) flag(name string, value bool) {
	f.key(name, ggufBool)
	f.put(value)
}

func (f *ggufFile) texts(name string, values ...string) {
	f.key(name, ggufArray)
	f.put(uint32(ggufString))
	f.put(uint64(len(values)))
	for _, v := range values {
		f.str(v)
	}
}

func (f *ggufFile) numbers(name string, values ...int32) {
	f.key(name, ggufArray)
	f.put(uint32(ggufInt32))
	f.put(uint64(len(values)))
	for _, v := range values {
		f.put(v)
	}
}

func (f *ggufFile) read(t *testing.T) *GGUF {
	t.Helper()
	f.b.WriteString("GGUF")
	_ = binary.Write(&f.b, binary.LittleEndian, uint32(3))
	_ = binary.Write(&f.b, binary.LittleEndian, uint64(0))
	_ = binary.Write(&f.b, binary.LittleEndian, uint64(f.pairs))
	f.b.Write(f.body.Bytes())
	g, err := ReadGGUF(&f.b)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// byteLevelGGUF builds a minimal byte-level BPE GGUF fixture with an optional add_bos_token flag.
func byteLevelGGUF(pre string, addBOS *bool) *ggufFile {
	f := &ggufFile{}
	f.text("tokenizer.ggml.model", ggufByteBPE)
	if pre != "" {
		f.text("tokenizer.ggml.pre", pre)
	}
	f.texts("tokenizer.ggml.tokens", "a", "b", "Ġ", "ab", "Ġab", "<start-a>")
	f.numbers("tokenizer.ggml.token_type", 1, 1, 1, 1, 1, 3)
	f.texts("tokenizer.ggml.merges", "a b", "Ġ ab")
	f.number("tokenizer.ggml.bos_token_id", 5)
	if addBOS != nil {
		f.flag("tokenizer.ggml.add_bos_token", *addBOS)
	}
	return f
}

// Verifies GGUF byte-level BPE uses the generic default split (or rejects custom pre-tokenizers unless fallback is requested) and respects add_bos_token.
func TestGGUFByteLevelVocabularyReadsWhatTheFileStates(t *testing.T) {
	yes := true
	for _, tc := range []struct {
		pre    string
		addBOS *bool
		framed []int
	}{{"", nil, []int{3, 4}}, {"default", nil, []int{3, 4}}, {"default", &yes, []int{5, 3, 4}}} {
		snapshot, err := byteLevelGGUF(tc.pre, tc.addBOS).read(t).Tokenizer()
		if err != nil {
			t.Fatalf("pre %q: %v", tc.pre, err)
		}
		e, err := snapshot.Tokenizer.Encode("ab ab", Options{Frame: true})
		if err != nil || !slices.Equal(e.IDs, tc.framed) {
			t.Errorf("pre %q add_bos %v: %v %v, want %v", tc.pre, tc.addBOS, e.IDs, err, tc.framed)
		}
		if role := snapshot.Tokenizer.Roles()["bos"]; role != "<start-a>" {
			t.Errorf("pre %q: BOS token is %q, want <start-a>", tc.pre, role)
		}
		if snapshot.AddBOS != (tc.addBOS != nil && *tc.addBOS) {
			t.Errorf("pre %q: AddBOS %t", tc.pre, snapshot.AddBOS)
		}
	}
	custom := byteLevelGGUF("pre-a", nil).read(t)
	if _, err := custom.Tokenizer(); err == nil || !strings.Contains(err.Error(), `"pre-a"`) {
		t.Errorf("expected error for custom pre-tokenizer, got %v", err)
	}
	fallback, err := custom.DefaultTokenizer()
	if err != nil {
		t.Fatalf("DefaultTokenizer() error = %v", err)
	}
	if e, err := fallback.Tokenizer.Encode("ab ab", Options{}); err != nil || !slices.Equal(e.IDs, []int{3, 4}) {
		t.Errorf("DefaultTokenizer() encoded %v (err=%v), want [3 4]", e.IDs, err)
	}
}

// Verifies every split regex in ggufDefaultPre compiles successfully.
func TestEveryGGUFPreTokenizerCompiles(t *testing.T) {
	splits := make([]part, 0, len(ggufDefaultPre))
	for _, expr := range ggufDefaultPre {
		splits = append(splits, part{"type": "Split", "pattern": part{"Regex": expr}, "behavior": "Isolated", "invert": false})
	}
	doc := part{"version": "2.0", "pre_tokenizer": part{"type": "Sequence", "pretokenizers": splits},
		"model": part{"type": "WordLevel", "vocab": part{"a": 0}, "unk_token": "a"}}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := FromJSON(data); err != nil {
		t.Errorf("ggufDefaultPre: %v", err)
	}
}

// digitGGUF builds a byte-level BPE GGUF stating pre whose vocabulary holds 1, 2, 3, 12 and 123, with the merges that join them when
// withMerges is true.
func digitGGUF(t *testing.T, pre string, withMerges bool) *GGUF {
	t.Helper()
	f := &ggufFile{}
	f.text("tokenizer.ggml.model", ggufByteBPE)
	f.text("tokenizer.ggml.pre", pre)
	f.texts("tokenizer.ggml.tokens", "1", "2", "3", "12", "123")
	f.numbers("tokenizer.ggml.token_type", 1, 1, 1, 1, 1)
	if withMerges {
		f.texts("tokenizer.ggml.merges", "1 2", "12 3")
	}
	return f.read(t)
}

// splitJSON returns a byte-level BPE tokenizer.json whose pre-tokenizer splits with expr before its ByteLevel step and whose model sets
// ignore_merges, with a vocabulary of its own that a GGUF file's replaces.
func splitJSON(t *testing.T, expr string, ignoreMerges bool) []byte {
	t.Helper()
	data, err := json.Marshal(part{
		"version":    "1.0",
		"normalizer": nil,
		"pre_tokenizer": part{"type": "Sequence", "pretokenizers": []part{
			{"type": "Split", "pattern": part{"Regex": expr}, "behavior": "Isolated", "invert": false},
			{"type": "ByteLevel", "add_prefix_space": false, "trim_offsets": true, "use_regex": false},
		}},
		"model":   part{"type": "BPE", "vocab": part{"x": 0, "y": 1, "xy": 2}, "merges": []string{"x y"}, "ignore_merges": ignoreMerges},
		"decoder": part{"type": "ByteLevel", "add_prefix_space": true, "trim_offsets": true, "use_regex": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Verifies a pre-tokenizer read from a tokenizer.json tokenizes a GGUF file's own vocabulary as that tokenizer.json's pre-tokenizer and
// model settings say: single digits split apart, up to three digits group and merge by the file's merges, and ignore_merges takes a
// whole word from the vocabulary even without merges.
func TestGGUFTokenizesWithAPreReadFromTokenizerJSON(t *testing.T) {
	for _, tc := range []struct {
		name         string
		expr         string
		ignoreMerges bool
		withMerges   bool
		want         []int
	}{
		{"single digits", `\p{N}`, false, true, []int{0, 1, 2}},
		{"three digits without merges", `\p{N}{1,3}`, false, false, []int{0, 1, 2}},
		{"three digits merged", `\p{N}{1,3}`, false, true, []int{4}},
		{"three digits ignoring merges", `\p{N}{1,3}`, true, false, []int{4}},
	} {
		pre, err := PreOf("pre-a", splitJSON(t, tc.expr, tc.ignoreMerges))
		if err != nil {
			t.Fatalf("%s: PreOf() error = %v", tc.name, err)
		}
		g := digitGGUF(t, "pre-a", tc.withMerges)
		if _, err := g.Tokenizer(); err == nil {
			t.Fatalf("%s: Tokenizer() built a stated pre-tokenizer it does not hold", tc.name)
		}
		snapshot, err := g.TokenizerWith(pre)
		if err != nil {
			t.Fatalf("%s: TokenizerWith() error = %v", tc.name, err)
		}
		if e, err := snapshot.Tokenizer.Encode("123", Options{}); err != nil || !slices.Equal(e.IDs, tc.want) {
			t.Errorf("%s: Encode(123) = %v (%v), want %v", tc.name, e, err, tc.want)
		}
		if text, err := snapshot.Tokenizer.Decode(tc.want, false); err != nil || text != "123" {
			t.Errorf("%s: Decode(%v) = %q (%v), want 123", tc.name, tc.want, text, err)
		}
	}
}

// Verifies TokenizerWith refuses a pre-tokenizer read for another identifier or a file stating none, and PreOf refuses a tokenizer.json
// that is not byte-level BPE.
func TestGGUFPreMustMatchWhatTheFileStates(t *testing.T) {
	pre, err := PreOf("pre-a", splitJSON(t, `\p{N}`, false))
	if err != nil {
		t.Fatal(err)
	}
	for _, stated := range []string{"pre-b", "default", ""} {
		g := byteLevelGGUF(stated, nil).read(t)
		if _, err := g.TokenizerWith(pre); err == nil {
			t.Errorf("TokenizerWith() accepted a pre-tokenizer read for pre-a on a file stating %q", stated)
		}
		if got := g.StatedPre(); got != strings.TrimPrefix(stated, "default") {
			t.Errorf("StatedPre() = %q for a file stating %q", got, stated)
		}
	}
	for name, doc := range map[string]string{
		"word level": `{"model":{"type":"WordLevel","vocab":{"a":0},"unk_token":"a"}}`,
		"metaspace":  `{"pre_tokenizer":{"type":"Metaspace","replacement":"\u2581"},"model":{"type":"BPE","vocab":{"a":0},"merges":[]}}`,
	} {
		if _, err := PreOf("pre-a", []byte(doc)); err == nil {
			t.Errorf("PreOf() accepted a %s tokenizer.json", name)
		}
	}
	if _, err := PreOf("", splitJSON(t, `\p{N}`, false)); err == nil {
		t.Error("PreOf() accepted an empty identifier")
	}
}

// Verifies Repos reads the source repository as a URL or as a bare ID, then the model's own repository, then its base models, and skips
// site sections, other hosts, extra path parts, and repeats.
func TestGGUFReposComeInTheOrderTheyMatch(t *testing.T) {
	f := &ggufFile{}
	f.text("general.source.repo_url", "https://huggingface.co/datasets/vendor-a/data-a")
	f.text("general.source.url", "https://example.com/vendor-a/model-c")
	f.text("general.source.huggingface.repository", "vendor-a/model-a")
	f.text("general.repo_url", "https://huggingface.co/vendor-a/model-a-tuned")
	f.number("general.base_model.count", 2)
	f.text("general.base_model.0.repo_url", "https://huggingface.co/vendor-a/model-a")
	f.text("general.base_model.1.repo_url", "https://huggingface.co/vendor-b/model-b/tree/main")
	if got, want := f.read(t).Repos(), []string{"vendor-a/model-a", "vendor-a/model-a-tuned", "vendor-b/model-b"}; !slices.Equal(got, want) {
		t.Errorf("Repos() = %v, want %v", got, want)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// Verifies ReadGGUF enforces the 512 MiB decoded metadata budget, skips unneeded keys, and stores typed slices.
func TestGGUFBudgetAndTypedSlices(t *testing.T) {
	var header bytes.Buffer
	header.WriteString("GGUF")
	put := func(v any) { _ = binary.Write(&header, binary.LittleEndian, v) }
	put(uint32(3))
	put(uint64(0))
	put(uint64(1))
	key := "tokenizer.ggml.token_type"
	put(uint64(len(key)))
	header.WriteString(key)
	put(uint32(ggufArray))
	put(uint32(ggufUint32))
	put(uint64(ggufMaxArray))
	_, err := ReadGGUF(io.MultiReader(&header, zeroReader{}))
	if err == nil || !strings.Contains(err.Error(), "GGUF metadata exceeds the 512 MiB limit") {
		t.Fatalf("ReadGGUF(oversized array) error = %v, want 512 MiB budget error", err)
	}

	// Verify skipped non-tokenizer keys are discarded while real tokenizer metadata parses into typed slices.
	f := byteLevelGGUF("default", nil)
	f.text("general.architecture", "arch-a")
	f.number("arch-a.context_length", 65536)
	f.number("arch-a.block_count", 32)
	f.numbers("arch-a.rope_freqs", 1, 2, 3, 4)
	f.text("arch-a.unused_note", "skip me")
	f.key("tokenizer.ggml.scores", ggufArray)
	f.put(uint32(ggufFloat32))
	f.put(uint64(2))
	f.put(float32(-1.5))
	f.put(float32(-0.5))
	g := f.read(t)
	if _, kept := g.Meta["arch-a.block_count"]; kept {
		t.Fatal("unneeded scalar key arch-a.block_count was kept in Meta")
	}
	if _, kept := g.Meta["arch-a.rope_freqs"]; kept {
		t.Fatal("unneeded array key arch-a.rope_freqs was kept in Meta")
	}
	if _, kept := g.Meta["arch-a.unused_note"]; kept {
		t.Fatal("unneeded string key arch-a.unused_note was kept in Meta")
	}
	if g.ContextLength() != 65536 {
		t.Fatalf("ContextLength() = %d, want 65536", g.ContextLength())
	}
	if _, ok := g.Meta["tokenizer.ggml.tokens"].([]string); !ok {
		t.Fatalf("tokens type = %T, want []string", g.Meta["tokenizer.ggml.tokens"])
	}
	if _, ok := g.Meta["tokenizer.ggml.token_type"].([]int64); !ok {
		t.Fatalf("token_type type = %T, want []int64", g.Meta["tokenizer.ggml.token_type"])
	}
	if _, ok := g.Meta["tokenizer.ggml.scores"].([]float64); !ok {
		t.Fatalf("scores type = %T, want []float64", g.Meta["tokenizer.ggml.scores"])
	}
	snapshot, err := g.Tokenizer()
	if err != nil {
		t.Fatalf("Tokenizer() error = %v", err)
	}
	if e, err := snapshot.Tokenizer.Encode("ab ab", Options{}); err != nil || !slices.Equal(e.IDs, []int{3, 4}) {
		t.Fatalf("Encode() = %v (err=%v), want [3 4]", e.IDs, err)
	}
}

// snapshotDir writes files into a temporary directory and returns it as a Dir.
func snapshotDir(t *testing.T, files map[string]string) Dir {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return Dir(dir)
}

// ranksA defines tiktoken ranks for a, b, space, and ab.
const ranksA = "YQ== 0\nYg== 1\nIA== 2\nYWI= 3\n"

// moduleA is a sample Python tokenizer module defining pat_str, reserved tokens, and chunk/run bounds.
const moduleA = `import tiktoken

TIKTOKEN_MAX_ENCODE_CHARS = 400_000
MAX_NO_WHITESPACES_CHARS = 25_000


class TokenizerA:
    num_reserved_special_tokens = 4
    pat_str = "|".join(
        [
            r"""[a-z]+""",  # words
            r"""\s+""",
        ]
    )

    def __init__(self, path):
        self.model = tiktoken.Encoding(
            pat_str=self.pat_str,
            name=path,
        )
`

// Verifies tiktoken rank files read pat_str, reserved IDs, and bounds from the Python tokenizer module.
func TestRankFileReadsThePatternItsModuleStates(t *testing.T) {
	config := `{"auto_map":{"AutoTokenizer":["tokenization_a.TokenizerA",null]},"added_tokens_decoder":{"4":{"content":"<|a|>","special":true}}}`
	snapshot, err := Load(snapshotDir(t, map[string]string{"tiktoken.model": ranksA, "tokenization_a.py": moduleA, "tokenizer_config.json": config}))
	if err != nil {
		t.Fatal(err)
	}
	tok := snapshot.Tokenizer
	if e, err := tok.Encode("ab ab", Options{}); err != nil || !slices.Equal(e.IDs, []int{3, 2, 3}) {
		t.Errorf("ab ab encodes as %v %v", e.IDs, err)
	}
	if e, err := tok.Encode("<|a|>ab", Options{Specials: true}); err != nil || !slices.Equal(e.IDs, []int{4, 3}) {
		t.Errorf("unexpected encoding for <|a|>ab: %v %v", e.IDs, err)
	}
	if tok.Size() != 8 {
		t.Errorf("got size %d, want 8 (4 ranks + 4 reserved)", tok.Size())
	}
	if rt, ok := tok.(*rankTokenizer); !ok || rt.chunk != 400_000 || rt.run != 25_000 {
		t.Errorf("unexpected bounds on rankTokenizer: %+v", tok)
	}
	if _, err := Load(snapshotDir(t, map[string]string{"tiktoken.model": ranksA})); err == nil || !strings.Contains(err.Error(), "split pattern") {
		t.Errorf("expected missing split pattern error, got %v", err)
	}
}

// Verifies static Python string expression evaluation and rejection of dynamic expressions.
func TestPythonStringsReadAsPythonReadsThem(t *testing.T) {
	for expr, want := range map[string]string{
		`"a" 'b'`:                   "ab",
		`("a" + r"\d")`:             `a\d`,
		`"|".join(["x", 'y',])`:     "x|y",
		`"-".join(("x" "z", "y"))`:  "xz-y",
		`"\x41\n\q"`:                "A\n\\q",
		`r"""a"b"""`:                `a"b`,
		"\"a\" \\\n  \"b\"  # tail": "ab",
	} {
		if got, err := pythonString(expr); err != nil || got != want {
			t.Errorf("%s parsed as %q (err=%v), want %q", expr, got, err, want)
		}
	}
	for _, expr := range []string{`f"a{b}"`, `self.pat_str,`, `"a".upper()`, `"a`} {
		if got, err := pythonString(expr); err == nil {
			t.Errorf("expected error for %s, got %q", expr, got)
		}
	}
}

// Verifies Wanted and Readable file matching rules.
func TestWantedFiles(t *testing.T) {
	for name, want := range map[string]bool{"tokenizer.json": true, "tokenization_a.py": true, "sub/tokenization_a.py": false,
		"modeling_a.py": false, "config.json": false, "model-a.safetensors": false} {
		if Wanted(name) != want {
			t.Errorf("Wanted(%q) = %t, want %t", name, !want, want)
		}
	}
	if !Readable([]string{"vocab.json", "merges.txt"}) || Readable([]string{"vocab.json", "tokenizer_config.json"}) {
		t.Error("Readable does not match Load's supported files")
	}
}

// foldSample returns every rune below U+0400 and runes from wider cased and uncased blocks, each as a one-rune string.
func foldSample() []string {
	var sample []string
	for r := rune(0); r < 0x400; r++ {
		sample = append(sample, string(r))
	}
	for _, r := range []rune{0x1E00, 0x1E9E, 0x1EFF, 0x1FBE, 0x2126, 0x212A, 0x212B, 0x2C00, 0x2C30, 0x4E00, 0x9FFF, 0xAC00, 0xFF21, 0xFF41,
		0x10400, 0x10428, 0x1044F, 0x1F600, 0x10FFFF} {
		sample = append(sample, string(r))
	}
	return sample
}

// Verifies the pattern translator folds case itself exactly as regexp2 folds the same pattern, so regexp2 never receives the i option and
// never folds a class one rune at a time. The cases cover wide and narrow ranges, a negated class, an astral range, literals and option
// groups that combine i with other options, and each is compared with regexp2 compiling the source with i on. regexp2 also adds the plain
// lowercase form to a folded class for every rune in it, which puts i and I in any class with U+0130, so no compared class has U+0130.
func TestPatternsFoldCaseAsRegexp2Does(t *testing.T) {
	optionI := regexp.MustCompile(`\(\?[A-Za-z-]*i[A-Za-z-]*[:)]`)
	sample := foldSample()
	for _, c := range []struct{ source, engine string }{
		{`(?im)[\x{80}-\x{12F}\x{131}-\x{2FF}]`, "(?im)[\u0080-\u012F\u0131-\u02FF]"},
		{`(?i)[a-z\x{4E00}-\x{9FFF}]`, "(?i)[a-z\u4E00-\u9FFF]"},
		{`(?i)[^\x{80}-\x{12F}]`, "(?i)[^\u0080-\u012F]"},
		{`(?xi:[\x{1E00}-\x{1EFF}])`, "(?xi:[\u1E00-\u1EFF])"},
		{`(?i)[\x{2100}-\x{214F}]`, "(?i)[\u2100-\u214F]"},
		{`(?i)[\x{10400}-\x{1044F}]`, "(?i)[\U00010400-\U0001044F]"},
		{`(?si:k|s|\x{B5}|\x{3C3})`, "(?si:k|s|\u00B5|\u03C3)"},
		{`(?i)[\x{0}-\x{12F}]`, "(?i)[\\x00-\u012F]"},
	} {
		translated, err := pattern.Translate(c.source, pattern.Fancy)
		if err != nil {
			t.Fatalf("Translate(%q) error = %v", c.source, err)
		}
		if optionI.MatchString(translated) {
			t.Errorf("Translate(%q) = %q passes the i option to regexp2", c.source, translated)
		}
		got := regexp2.MustCompile(`\A(?:`+translated+`)\z`, regexp2.None)
		want := regexp2.MustCompile(`\A(?:`+c.engine+`)\z`, regexp2.None)
		for _, s := range sample {
			matched, err := got.MatchString(s)
			if err != nil {
				t.Fatal(err)
			}
			folded, err := want.MatchString(s)
			if err != nil {
				t.Fatal(err)
			}
			if matched != folded {
				t.Errorf("%s matches %U: %t, regexp2 with i on: %t", c.source, []rune(s)[0], matched, folded)
			}
		}
	}
}

// Verifies a category folded by the translator matches each rune that shares a simple case folding orbit with a rune in the category, an
// inline option group keeps its meaning in each dialect (Oniguruma's m lets the dot match a newline and Fancy's m lets $ match at a line
// end), POSIX brackets fold, and the POSIX graph sets compile.
func TestPatternOptionGroupsKeepTheirDialectMeaning(t *testing.T) {
	meets := func(s string, table *unicode.RangeTable) bool {
		r := []rune(s)[0]
		for f := unicode.SimpleFold(r); ; f = unicode.SimpleFold(f) {
			if unicode.Is(table, f) {
				return true
			}
			if f == r {
				return false
			}
		}
	}
	upper, err := pattern.Compile(`\A(?i)\p{Lu}\z`, pattern.Fancy)
	if err != nil {
		t.Fatal(err)
	}
	notUpper, err := pattern.Compile(`\A(?i)\P{Lu}\z`, pattern.Fancy)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range foldSample() {
		want := meets(s, unicode.Lu)
		if got, _ := upper.MatchString(s); got != want {
			t.Errorf(`(?i)\p{Lu} matches %U: %t, want %t`, []rune(s)[0], got, want)
		}
		if got, _ := notUpper.MatchString(s); got == want {
			t.Errorf(`(?i)\P{Lu} matches %U: %t, want %t`, []rune(s)[0], got, !want)
		}
	}
	for _, c := range []struct {
		expr    string
		dialect pattern.Dialect
		text    string
		want    bool
	}{
		{"(?m)a.b", pattern.Oniguruma, "a\nb", true},
		{"a.b", pattern.Oniguruma, "a\nb", false},
		{"(?m)a$", pattern.Fancy, "a\nb", true},
		{"a$", pattern.Fancy, "a\nb", false},
		{"(?im:A$)", pattern.Fancy, "a\nb", true},
		{`\A[[:^graph:]]\z`, pattern.Oniguruma, " ", true},
		{`\A[[:^graph:]]\z`, pattern.Oniguruma, "a", false},
		{`\A[[:graph:]]\z`, pattern.Oniguruma, "\u00A0", false},
		{`\A[[:print:]]\z`, pattern.Oniguruma, "\u00A0", true},
		{`\A[[:print:]]\z`, pattern.Oniguruma, "\u0378", false},
		{`\A(?i)[[:ascii:]]\z`, pattern.Oniguruma, "\u212A", true},
		{`\A(?i)[[:ascii:]]\z`, pattern.Oniguruma, "\u017F", true},
		{`\A(?i)[[:ascii:]]\z`, pattern.Oniguruma, "\u0100", false},
		{`\A(?i)\x{41}\z`, pattern.Fancy, "a", true},
		{`\A(?i)[a-]\z`, pattern.Fancy, "A", true},
	} {
		re, err := pattern.Compile(c.expr, c.dialect)
		if err != nil {
			t.Fatalf("Compile(%q) error = %v", c.expr, err)
		}
		if got, _ := re.MatchString(c.text); got != c.want {
			t.Errorf("%q matches %q: %t, want %t", c.expr, c.text, got, c.want)
		}
	}
}
