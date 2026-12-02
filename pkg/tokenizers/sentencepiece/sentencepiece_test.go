package sentencepiece

import (
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func protoField(num, wire int, payload []byte) []byte {
	out := binary.AppendUvarint(nil, uint64(num<<3|wire))
	if wire == 2 {
		out = binary.AppendUvarint(out, uint64(len(payload)))
	}
	return append(out, payload...)
}

func protoPiece(p Piece) []byte {
	body := protoField(1, 2, []byte(p.Text))
	body = append(body, protoField(2, 5, binary.LittleEndian.AppendUint32(nil, math.Float32bits(p.Score)))...)
	body = append(body, protoField(3, 0, []byte{byte(p.Kind)})...)
	return protoField(1, 2, body)
}

// A serialized model of the pieces with the model type and more trainer fields, its normalizer the identity
func buildModel(kind Type, trainerExtra []byte, pieces ...Piece) []byte {
	var out []byte
	for _, p := range pieces {
		out = append(out, protoPiece(p)...)
	}
	out = append(out, protoField(2, 2, append(protoField(3, 0, []byte{byte(kind)}), trainerExtra...))...)
	return append(out, protoField(3, 2, protoField(1, 2, []byte("identity")))...)
}

func mustLoad(t *testing.T, serialized []byte) *Processor {
	t.Helper()
	p, err := New(serialized)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// MakeBaseModelProto of the C++ tests: <unk>, <s>, </s>
func base(more ...Piece) []Piece {
	return append([]Piece{{"<unk>", 0, Unknown}, {"<s>", 0, Control}, {"</s>", 0, Control}}, more...)
}

// The pieces a model segments normalized text into, as Model::Encode gives them
func segments(t *testing.T, kind Type, pieces []Piece, text string) []string {
	t.Helper()
	spec := DefaultSpec()
	spec.Type = kind
	model, _, err := newModel(pieces, spec)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range model.encode(text) {
		out = append(out, e.piece)
	}
	return out
}

// The pieces of EncodeTest in bpe_model_test.cc and unigram_model_test.cc
func encodeTestPieces() []Piece {
	return base(Piece{"ab", 0, Normal}, Piece{"cd", -0.1, Normal}, Piece{"abc", -0.2, Normal}, Piece{"a", -0.3, Normal},
		Piece{"b", -0.4, Normal}, Piece{"c", -0.5, Normal}, Piece{"ABC", -0.5, UserDefined}, Piece{"abcdabcd", -0.5, UserDefined},
		Piece{"q", -0.5, UserDefined}, Piece{"r", -0.5, UserDefined}, Piece{"qr", -0.5, Normal})
}

// EncodeTest of bpe_model_test.cc and of unigram_model_test.cc, which expect the same segments of the same pieces
func TestTheReferenceEncodeTests(t *testing.T) {
	for _, kind := range []Type{BPE, Unigram} {
		for text, want := range map[string][]string{
			"abc":          {"abc"},
			"AB":           {"A", "B"},
			"abcd":         {"ab", "cd"},
			"abcc":         {"abc", "c"},
			"xabcabaabcdd": {"x", "abc", "ab", "a", "ab", "cd", "d"},
			"xyz東京":        {"x", "y", "z", "東", "京"},
			"ABC":          {"ABC"},
			"abABCcd":      {"ab", "ABC", "cd"},
			"ababcdabcdcd": {"ab", "abcdabcd", "cd"},
			"abqrcd":       {"ab", "q", "r", "cd"},
		} {
			if got := segments(t, kind, encodeTestPieces(), text); !slices.Equal(got, want) {
				t.Errorf("model %d segments %q as %v, want %v", kind, text, got, want)
			}
		}
		if got := segments(t, kind, encodeTestPieces(), ""); len(got) != 0 {
			t.Errorf("model %d segments nothing as %v", kind, got)
		}
	}
}

// EncodeAmbiguousTest of bpe_model_test.cc: the leftmost pair merges first, and a better pair before a worse one
func TestBPEAmbiguousMerges(t *testing.T) {
	pieces := base(Piece{"aa", -0.1, Normal}, Piece{"bb", -0.2, Normal}, Piece{"ab", -0.3, Normal}, Piece{"a", -0.4, Normal},
		Piece{"b", -0.5, Normal})
	for text, want := range map[string][]string{
		"aaa":    {"aa", "a"},
		"aabb":   {"aa", "bb"},
		"aaabbb": {"aa", "a", "bb", "b"},
		"aaaba":  {"aa", "ab", "a"},
		// The first byte of あ alone, which is no character and stays one piece
		"\xe3": {"\xe3"},
	} {
		if got := segments(t, BPE, pieces, text); !slices.Equal(got, want) {
			t.Errorf("%q segments as %v, want %v", text, got, want)
		}
	}
}

// EncodeWithUnusedTest of bpe_model_test.cc: an unused piece merges, then is split back into the pairs that formed it; and
// SampleModelTest's EncodeTest without sampling, where the merge of "cd" leaves the pair "abc" stale
func TestBPEUnusedPiecesAndStalePairs(t *testing.T) {
	pieces := base(Piece{"abcd", 10, Normal}, Piece{"abc", 5, Normal}, Piece{"ab", 2, Normal}, Piece{"cd", 1, Normal}, Piece{"a", 0, Normal},
		Piece{"b", 0, Normal}, Piece{"c", 0, Normal}, Piece{"d", 0, Normal})
	if got := segments(t, BPE, pieces, "abcd"); !slices.Equal(got, []string{"abcd"}) {
		t.Errorf("no unused: %v", got)
	}
	pieces[3].Kind = Unused
	if got := segments(t, BPE, pieces, "abcd"); !slices.Equal(got, []string{"abc", "d"}) {
		t.Errorf("abcd unused: %v", got)
	}
	pieces[5].Kind = Unused
	if got := segments(t, BPE, pieces, "abcd"); !slices.Equal(got, []string{"abc", "d"}) {
		t.Errorf("abcd and ab unused: %v", got)
	}
	pieces[4].Kind, pieces[5].Kind = Unused, Normal
	if got := segments(t, BPE, pieces, "abcd"); !slices.Equal(got, []string{"ab", "c", "d"}) {
		t.Errorf("abcd and abc unused: %v", got)
	}
	sample := base(Piece{"ab", 0, Normal}, Piece{"cd", -0.1, Normal}, Piece{"abc", -0.2, Normal}, Piece{"abcd", -0.3, Normal})
	if got := segments(t, BPE, sample, "abcd"); !slices.Equal(got, []string{"abcd"}) {
		t.Errorf("the sample model without sampling: %v", got)
	}
}

// EncodeWithDeepUnusedMergeChainTest of bpe_model_test.cc: splitting unused pieces back stops a hundred levels down
func TestBPEResegmentationStopsAtItsDepth(t *testing.T) {
	const depth = 101
	pieces := base()
	var chars []string
	for i := 0; i <= depth+1; i++ {
		c := string(rune(0x1000 + i))
		chars = append(chars, c)
		pieces = append(pieces, Piece{c, 0, Normal})
	}
	merged := chars[0] + chars[1]
	pieces = append(pieces, Piece{merged, -1, Unused})
	for i := 1; i <= depth; i++ {
		merged += chars[i+1]
		pieces = append(pieces, Piece{merged, -float32(i + 1), Unused})
	}
	got := segments(t, BPE, pieces, strings.Join(chars, ""))
	want := append([]string{chars[0] + chars[1]}, chars[2:]...)
	if !slices.Equal(got, want) {
		t.Errorf("%d pieces, want %d starting %q", len(got), len(want), want[0])
	}
}

// ControlSymbolsNoMergeTest of bpe_model_test.cc: a control piece is never formed by merging
func TestBPENeverFormsControlPieces(t *testing.T) {
	pieces := base(Piece{"<", -1, Normal}, Piece{"s", -1, Normal}, Piece{">", -1, Normal}, Piece{"<s", 0, Normal}, Piece{"u", -1, Normal},
		Piece{"n", -1, Normal}, Piece{"k", -1, Normal}, Piece{"<u", 0, Normal}, Piece{"nk", 0, Normal}, Piece{"nk>", 0, Normal})
	if got := segments(t, BPE, pieces, "<s>"); !slices.Equal(got, []string{"<s", ">"}) {
		t.Errorf("<s> segments as %v", got)
	}
	if got := segments(t, BPE, pieces, "<unk>"); !slices.Equal(got, []string{"<u", "nk>"}) {
		t.Errorf("<unk> segments as %v", got)
	}
}

// EncodeWithUnusedTest of unigram_model_test.cc: an unused piece is no node of the best path
func TestUnigramSkipsUnusedPieces(t *testing.T) {
	pieces := base(Piece{"abcd", 10, Normal}, Piece{"abc", 5, Normal}, Piece{"ab", 2, Normal}, Piece{"cd", 1, Normal}, Piece{"a", 0, Normal},
		Piece{"b", 0, Normal}, Piece{"c", 0, Normal}, Piece{"d", 0, Normal})
	if got := segments(t, Unigram, pieces, "abcd"); !slices.Equal(got, []string{"abcd"}) {
		t.Errorf("no unused: %v", got)
	}
	pieces[3].Kind = Unused
	if got := segments(t, Unigram, pieces, "abcd"); !slices.Equal(got, []string{"abc", "d"}) {
		t.Errorf("abcd unused: %v", got)
	}
	pieces[5].Kind = Unused
	if got := segments(t, Unigram, pieces, "abcd"); !slices.Equal(got, []string{"abc", "d"}) {
		t.Errorf("abcd and ab unused: %v", got)
	}
	pieces[4].Kind, pieces[5].Kind = Unused, Normal
	if got := segments(t, Unigram, pieces, "abcd"); !slices.Equal(got, []string{"ab", "cd"}) {
		t.Errorf("abcd and abc unused: %v", got)
	}
}

// ControlSymbolsNoSegmentTest and ControlTokenMergeTest of unigram_model_test.cc: a control piece is never matched in text
func TestControlPiecesAreNeverMatched(t *testing.T) {
	pieces := base(Piece{"<", -1, Normal}, Piece{"s", -1, Normal}, Piece{">", -1, Normal}, Piece{"<s", 0, Normal}, Piece{"u", -1, Normal},
		Piece{"n", -1, Normal}, Piece{"k", -1, Normal}, Piece{"<u", 0, Normal}, Piece{"nk>", 0, Normal})
	if got := segments(t, Unigram, pieces, "<s>"); !slices.Equal(got, []string{"<s", ">"}) {
		t.Errorf("<s> segments as %v", got)
	}
	if got := segments(t, Unigram, pieces, "<unk>"); !slices.Equal(got, []string{"<u", "nk>"}) {
		t.Errorf("<unk> segments as %v", got)
	}
	spec := DefaultSpec()
	model, _, err := newModel(base(Piece{"<", -1, Normal}, Piece{"s", -1, Normal}, Piece{">", -1, Normal}, Piece{"<s", 0, Normal}), spec)
	if err != nil {
		t.Fatal(err)
	}
	got := model.encode("<s>")
	if len(got) != 2 || got[0].piece != "<s" || got[0].id != 6 || got[1].piece != ">" || got[1].id != 5 {
		t.Errorf("<s> encodes as %+v", got)
	}
}

func TestBPEMergesBestScoringPairsLeftmostFirst(t *testing.T) {
	p := mustLoad(t, buildModel(BPE, nil, Piece{"<unk>", 0, Unknown}, Piece{"▁", -1, Normal}, Piece{"a", -2, Normal}, Piece{"b", -3, Normal},
		Piece{"ab", -0.5, Normal}, Piece{"▁ab", -0.25, Normal}, Piece{"abab", -4, Unused}, Piece{"ba", -0.5, Normal},
		Piece{"<sym>", 0, UserDefined}))
	for input, want := range map[string][]string{
		"ab":       {"▁ab"},
		"abab":     {"▁ab", "ab"},
		"aba":      {"▁ab", "a"},
		"bab":      {"▁", "ba", "b"},
		"ababab":   {"▁ab", "ab", "ab"},
		"a<sym>b":  {"▁", "a", "<sym>", "b"},
		"abc":      {"▁ab", "c"},
		"ab cc ab": {"▁ab", "▁", "cc", "▁ab"},
	} {
		if got, err := p.Pieces(input); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q encoded as %v %v, want %v", input, got, err, want)
		}
	}
	unused := mustLoad(t, buildModel(BPE, nil, Piece{"<unk>", 0, Unknown}, Piece{"▁", -1, Normal}, Piece{"a", -2, Normal},
		Piece{"b", -3, Normal}, Piece{"ab", -0.5, Unused}, Piece{"▁a", -0.75, Normal}))
	if got, err := unused.Pieces("b ab"); err != nil || !reflect.DeepEqual(got, []string{"▁", "b", "▁", "a", "b"}) {
		t.Errorf("unused merge %v %v", got, err)
	}
	if got, err := unused.Pieces("bab"); err != nil || !reflect.DeepEqual(got, []string{"▁", "b", "a", "b"}) {
		t.Errorf("unused piece split back %v %v", got, err)
	}
}

func TestPairOrderComparesScoreBitsAsFloats(t *testing.T) {
	bits := func(f float32) int32 { return int32(math.Float32bits(f)) }
	scores := []float32{-3.5, -1, -0.25, 0, 0.5, 2}
	for i, a := range scores {
		for j, b := range scores {
			if got := pairLess(symbolPair{score: bits(a)}, symbolPair{score: bits(b)}); got != (i < j) {
				t.Errorf("%v below %v reported %v", a, b, got)
			}
		}
	}
	if !pairLess(symbolPair{score: bits(-1), left: 5}, symbolPair{score: bits(-1), left: 2}) ||
		pairLess(symbolPair{score: bits(-1), left: 2}, symbolPair{score: bits(-1), left: 5}) {
		t.Error("equal scores must rank the leftmost pair highest")
	}
}

func TestWordAndCharModels(t *testing.T) {
	word := mustLoad(t, buildModel(Word, nil, Piece{"<unk>", 0, Unknown}, Piece{"▁hello", -1, Normal}, Piece{"</s>", 0, Control}))
	if got, err := word.Pieces("hello  there hello"); err != nil || !reflect.DeepEqual(got, []string{"▁hello", "▁there", "▁hello"}) {
		t.Errorf("word model %v %v", got, err)
	}
	if got, err := word.Pieces("x y"); err != nil || !reflect.DeepEqual(got, []string{"▁x▁y"}) {
		t.Errorf("word model unknown run %v %v", got, err)
	}
	char := mustLoad(t, buildModel(Char, nil, Piece{"<unk>", 0, Unknown}, Piece{"▁", -1, Normal}, Piece{"a", -1, Normal},
		Piece{"<x>", 0, UserDefined}))
	if got, err := char.Pieces("a<x>éüa"); err != nil || !reflect.DeepEqual(got, []string{"▁", "a", "<x>", "éü", "a"}) {
		t.Errorf("char model %v %v", got, err)
	}
}

func TestByteFallbackSpellsUnknownPiecesAsBytesAndDecodesThem(t *testing.T) {
	pieces := []Piece{{"<unk>", 0, Unknown}, {"▁", -1, Normal}, {"a", -1, Normal}}
	for i := 0; i < 256; i++ {
		pieces = append(pieces, Piece{byteToPiece(byte(i)), 0, Byte})
	}
	p := mustLoad(t, buildModel(Unigram, protoField(35, 0, []byte{1}), pieces...))
	got, err := p.Pieces("aé")
	if err != nil || !reflect.DeepEqual(got, []string{"▁", "a", "<0xC3>", "<0xA9>"}) {
		t.Errorf("byte fallback %v %v", got, err)
	}
	ids, _ := p.IDs("aé")
	if text := p.Decode(ids); text != "aé" {
		t.Errorf("decoded as %q", text)
	}
	spans, _ := p.Encode("aé")
	if len(spans) != 4 || spans[1].Start != 0 || spans[1].End != 1 || spans[2].Start != 1 || spans[3].End != 3 {
		t.Errorf("spans %+v", spans)
	}
}

func TestLoadErrors(t *testing.T) {
	wantErr := func(err error, msg string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), msg) {
			t.Fatalf("error %v, want one holding %q", err, msg)
		}
	}
	absent := filepath.Join(t.TempDir(), "absent.model")
	_, err := Load(absent)
	wantErr(err, absent)
	_, err = New([]byte{0x0a, 0x7f, 0x01})
	wantErr(err, "not a serialized model")
	_, err = New(nil)
	wantErr(err, "unk is not defined.")
	unk := Piece{"<unk>", 0, Unknown}
	_, err = New(buildModel(Unigram, nil, unk, unk))
	wantErr(err, "<unk> is already defined.")
	_, err = New(buildModel(BPE, nil, unk, Piece{"<unk2>", 0, Unknown}))
	wantErr(err, "unk is already defined.")
	_, err = New(buildModel(Unigram, nil, unk, Piece{"", 0, Normal}))
	wantErr(err, "piece must not be empty.")
	_, err = New(buildModel(Unigram, nil, unk, Piece{"a\x00b", 0, Normal}))
	wantErr(err, "piece must not include null character.")
	_, err = New(buildModel(Unigram, nil, unk, Piece{strings.Repeat("a", 8000), 0, Normal}))
	wantErr(err, "piece is too long.")
	_, err = New(buildModel(Unigram, nil, unk, Piece{"a", float32(math.NaN()), Normal}))
	wantErr(err, "score is NaN or Inf.")
	_, err = New(buildModel(Unigram, nil, unk))
	wantErr(err, "no pieces are loaded.")
	_, err = New(buildModel(Unigram, nil, unk, Piece{"<0x41>", 0, Byte}))
	wantErr(err, "byte piece <0x41> is found although `byte_fallback` is false.")
	_, err = New(buildModel(Unigram, protoField(35, 0, []byte{1}), unk, Piece{"<0x41>", 0, Byte}))
	wantErr(err, "there are not 256 byte pieces although `byte_fallback` is true.")
	_, err = New(buildModel(Unigram, protoField(35, 0, []byte{1}), unk, Piece{"<0xZZ>", 0, Byte}))
	wantErr(err, "byte piece <0xZZ> is invalid.")
	charsmap := func(blob []byte) []byte {
		model := protoPiece(Piece{"<unk>", 0, Unknown})
		model = append(model, protoPiece(Piece{"a", 0, Normal})...)
		return append(model, protoField(3, 2, protoField(2, 2, blob))...)
	}
	_, err = New(charsmap([]byte{1, 2, 3}))
	wantErr(err, "Blob for normalization rule is broken.")
	_, err = New(charsmap([]byte{0, 4, 0, 0, 1}))
	wantErr(err, "Trie data size exceeds the input blob size.")
	_, err = New(charsmap(append([]byte{4, 0, 0, 0}, make([]byte, 8)...)))
	wantErr(err, "Trie data size is not divisible by 1024.")
	_, err = New(charsmap(append(append([]byte{0, 4, 0, 0}, make([]byte, 1024)...), 'x')))
	wantErr(err, "normalized block must be null terminated.")
	if _, err := os.Stat(absent); err == nil {
		t.Fatal("a missing model appeared")
	}
}
