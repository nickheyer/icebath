package tokenizers

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// A cut of a pre-tokenizer: the text of each piece and the byte range of the input it stands for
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

// tk-encode's pre_tokenizers tests of the Whitespace, WhitespaceSplit, BertPreTokenizer, Punctuation and Digits components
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

// tk-encode's normalizers metaspace.rs CASES, read off released tokenizers 0.23.1, with offset the byte the input starts at in its sequence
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

// tk-encode's strip_accents.rs and utils.rs (Lowercase) tests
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

// A model of a tokenizer.json model object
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

// A byte level model as the pipeline runs it: each word turned into byte level characters first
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

// tk-encode's models/bpe/tests.rs: merges, unknown characters dropped, replaced and fused, byte fallback, ignore_merges, affixes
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

// A byte level BPE as tk-encode's tests build one: the 256 bytes at their own ids, more tokens and merges given in raw bytes
func byteLevelBPE(t *testing.T, extra map[string]int, merges [][2]string, more string) model {
	t.Helper()
	project := func(s string) string { return newText(s).byteLevel().s }
	vocab := map[string]int{}
	for b := 0; b < 256; b++ {
		vocab[string(byteRunes[b])] = b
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

// tk-encode's byte_level_merges_raw_bytes and byte_level_ignore_merges_whole_word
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

// tk-encode's models/unigram/tests.rs test_encode and test_encode2, runs of unknown characters fused as the model fuses them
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

// tokenizers' tk-serialize vendored.rs: a Unigram score read as serde_json reads it lands a bit off the correctly rounded value
func TestUnigramScoresAreReadAsSerdeJSONReadsThem(t *testing.T) {
	const literal = "-3.8403830528259277"
	correct, _ := strconv.ParseFloat(literal, 64)
	if got := serdeFloat(literal); got == correct {
		t.Errorf("%s read correctly rounded, which is not what the ids were made with", literal)
	}
	for _, simple := range []string{"0", "-1", "2.5", "1e3", "-0.125"} {
		want, _ := strconv.ParseFloat(simple, 64)
		if got := serdeFloat(simple); got != want {
			t.Errorf("%s read as %v", simple, got)
		}
	}
}

// tk-encode's vocab/bucket_added_vocabulary.rs sparse_ids_round_trip: the first added token, raw or normalized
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

// The converter's lowering of the BertProcessing and RobertaProcessing components into templates, tokenizers' tk-convert convert.rs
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

// Encoding::truncate of tk-encode's utils/truncation.rs: parts of max ids each, every one after the first opening with the stride ids before it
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

// alpha's pkg/tokenizers load_test.go: tokenizer.json is preferred to other files, and the settings' tokens are added in order from the
// next free id, as transformers' fast tokenizer adds a config's added_tokens_decoder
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

// alpha's load_test.go: a snapshot of no tokenizer file says which files are read
func TestLoadNamesTheFormatsWhenASnapshotShipsNone(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tokenizer_config.json"), []byte(`{"tokenizer_class":"TokenizerA"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(Dir(dir)); err == nil || !strings.Contains(err.Error(), Formats) {
		t.Fatalf("error %v", err)
	}
}

// A GGUF header as ggml's docs/gguf.md lays it out reads back key for key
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

// A GGUF file written key by key, as ggml's docs/gguf.md lays it out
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

// A byte-level vocabulary of a, b, a space and their merges, with a start token of the control type at id 5
func byteLevelGGUF(pre string, addBOS *bool) *ggufFile {
	f := &ggufFile{}
	f.text("tokenizer.ggml.model", "gpt2")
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

// A byte-level GGUF vocabulary is cut by the split rules of the pre-tokenizer the file states, the default rules when it states none, and
// framed only as the file asks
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
			t.Errorf("pre %q: the start token is %q", tc.pre, role)
		}
		if snapshot.AddBOS != (tc.addBOS != nil && *tc.addBOS) {
			t.Errorf("pre %q: AddBOS %t", tc.pre, snapshot.AddBOS)
		}
	}
	if _, err := byteLevelGGUF("pre-a", nil).read(t).Tokenizer(); err == nil || !strings.Contains(err.Error(), `"pre-a"`) {
		t.Errorf("a pre-tokenizer no rules are known for gave %v", err)
	}
}

// Every split rule of a stated pre-tokenizer compiles
func TestEveryGGUFPreTokenizerCompiles(t *testing.T) {
	for stated, pre := range ggufPre {
		splits := make([]part, 0, len(pre.splits))
		for _, expr := range pre.splits {
			splits = append(splits, part{"type": "Split", "pattern": part{"Regex": expr}, "behavior": "Isolated", "invert": false})
		}
		doc := part{"version": "2.0", "pre_tokenizer": part{"type": "Sequence", "pretokenizers": splits},
			"model": part{"type": "WordLevel", "vocab": part{"a": 0}, "unk_token": "a"}}
		data, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := FromJSON(data); err != nil {
			t.Errorf("%s: %v", stated, err)
		}
	}
}

// A snapshot folder with the files given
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

// The rank file of a, b, a space and ab
const ranksA = "YQ== 0\nYg== 1\nIA== 2\nYWI= 3\n"

// The Python tokenizer module of a snapshot with a tiktoken rank file: its split pattern joined from a list, its reserved ids, and a call
// that passes pat_str on as a keyword argument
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

// A tiktoken rank file is cut by the split pattern its snapshot's Python module states, with the ids the module reserves after the ranks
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
		t.Errorf("the special token and ab encode as %v %v", e.IDs, err)
	}
	if tok.Size() != 8 {
		t.Errorf("%d ids, want the 4 ranks and 4 reserved ids", tok.Size())
	}
	if rt, ok := tok.(*rankTokenizer); !ok || rt.chunk != 400_000 || rt.run != 25_000 {
		t.Errorf("the module's bounds were read as %+v", tok)
	}
	if _, err := Load(snapshotDir(t, map[string]string{"tiktoken.model": ranksA})); err == nil || !strings.Contains(err.Error(), "split pattern") {
		t.Errorf("a rank file without a module gave %v", err)
	}
}

// Python string expressions read as Python reads them, and expressions that need running are refused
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
			t.Errorf("%s reads as %q %v, want %q", expr, got, err, want)
		}
	}
	for _, expr := range []string{`f"a{b}"`, `self.pat_str,`, `"a".upper()`, `"a`} {
		if got, err := pythonString(expr); err == nil {
			t.Errorf("%s read as %q", expr, got)
		}
	}
}

// A repository's file belongs to its tokenizer snapshot when Load reads it or it is a Python tokenizer module at the top
func TestWantedFiles(t *testing.T) {
	for name, want := range map[string]bool{"tokenizer.json": true, "tokenization_a.py": true, "sub/tokenization_a.py": false,
		"modeling_a.py": false, "config.json": false, "model-a.safetensors": false} {
		if Wanted(name) != want {
			t.Errorf("Wanted(%q) is %t", name, !want)
		}
	}
	if !Readable([]string{"vocab.json", "merges.txt"}) || Readable([]string{"vocab.json", "tokenizer_config.json"}) {
		t.Error("Readable does not match the files Load reads")
	}
}
