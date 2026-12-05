package tiktoken

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// Excerpts of the rank files OpenAI publishes, each holding every token that is a part of the texts the tests encode, so the merges come
// out as they do with the whole file. They were cut from the files fetched from the addresses in encodings.go, whose sha256 matched the
// digests there
const (
	r50kExcerpt = `MA== 15 ZA== 67 ZQ== 68 aA== 71 bA== 75 bw== 78 cg== 81 dw== 86 IA== 220 aGU= 258 IHc= 266 b3I= 273 bGw= 297 bGQ= 335
MDA= 405 ZWw= 417 IHdvcg== 476 ZWxs 695 MDAw 830 IHdvcmxk 995 b3JsZA== 1764 MDAwMA== 2388 aGVs 2978 bG8= 5439 d29ybGQ= 6894
MDAwMDAwMDA= 8269 MDAwMDAw 10535 ZWxsbw== 11109 aGVsbA== 12758 bGxv 18798 MDAwMDA= 20483 d28= 21638 IHdv 24486 MDAwMDAwMA== 24598
MDAwMDAwMDAwMDAwMDAwMA== 25645 aGVsbG8= 31373 cmw= 45895`
	cl100kExcerpt = `Jw== 6 MA== 15 Xg== 61 YQ== 64 ZA== 67 ZQ== 68 aA== 71 bA== 75 bw== 78 cg== 81 cw== 82 dA== 83 dw== 86 eQ== 88 wg== 126
8A== 172 Cg== 198 IA== 220 hQ== 227 jQ== 235 kQ== 239 nw== 253 ICA= 256 ZXI= 261 cmU= 265 b3I= 269 IHc= 289 ZWw= 301 b2Q= 347 YXk= 352
aGU= 383 bG8= 385 bGQ= 509 ZWxs 616 bGw= 657 IAo= 720 dG8= 998 d28= 1146 ZGF5 1316 b3JsZA== 1410 IHdvcmxk 1917 IMI= 2188 J3Jl 2351
ICAK 2355 cmw= 2438 ZGE= 3315 IHdvcg== 4191 ZWxsbw== 4896 b2RheQ== 6423 8J8= 9468 CiAgCg== 14211 b2Rh 14320 d29ybGQ= 14957
aGVsbG8= 15339 IHdv 24670 CiAK 27907 dG9kYXk= 31213 cmVy 38149 aGVs 50222 d29y 50810 aGVsbA== 57195 dG9k 68987 J3I= 97670`
	o200kExcerpt = `MQ== 16 Mg== 17 Mw== 18 NA== 19 NQ== 20 ZA== 67 ZQ== 68 aA== 71 bA== 75 bw== 78 cg== 81 dw== 86 eA== 87 rw== 107 tg== 114
tw== 115 uw== 119 vA== 120 vQ== 121 5A== 160 5g== 162 5w== 163 6A== 164 7w== 171 IA== 220 gA== 222 gQ== 223 gw== 225 hA== 226 iA== 230
kQ== 239 lQ== 243 mg== 248 ICA= 256 b3I= 267 aGU= 273 IHc= 286 ZWw= 296 IGg= 312 IGhl 501 bGQ= 582 77w= 590 ZWxs 596 bGw= 680 bG8= 746
MTI= 899 d28= 1338 IGhlbA== 1392 5Ls= 1467 55o= 1563 55qE 1616 b3JsZA== 1733 MjM= 1860 6L0= 2004 5og= 2046 6K8= 2263 IHdvcmxk 2375
NDU= 2548 MzQ= 3020 77yB 3393 cmw= 3398 6IA= 3918 aGVs 4161 ZWxsbw== 6053 5Lu2 6095 IHdvcg== 6785 5oiR 7522 eHg= 7605 MTIz 7633
6L2v 9486 6L2v5Lu2 9941 6K+3 10394 aGVsbA== 10844 IHdv 11281 IGhlbGw= 15760 6ICD 18056 MjM0 20771 6K+V 21644 MzQ1 22901 d29ybGQ= 24169
aGVsbG8= 24912 eHh4eA== 30950 b3Js 32204 IGhlbGxv 40617 eHh4 49993 d29y 56090 5oiR55qE 61932 bGxv 72807 eHh4eHh4eHg= 92984
6ICD6K+V 111782 eHh4eHg= 162711 55qE6L2v5Lu2 181632`
	// The first 276 lines of r50k_base.tiktoken: the 256 single bytes and the first 20 merges
	r50kHead = `IQ== 0 Ig== 1 Iw== 2 JA== 3 JQ== 4 Jg== 5 Jw== 6 KA== 7 KQ== 8 Kg== 9 Kw== 10 LA== 11 LQ== 12 Lg== 13 Lw== 14 MA== 15 MQ== 16
Mg== 17 Mw== 18 NA== 19 NQ== 20 Ng== 21 Nw== 22 OA== 23 OQ== 24 Og== 25 Ow== 26 PA== 27 PQ== 28 Pg== 29 Pw== 30 QA== 31 QQ== 32 Qg== 33
Qw== 34 RA== 35 RQ== 36 Rg== 37 Rw== 38 SA== 39 SQ== 40 Sg== 41 Sw== 42 TA== 43 TQ== 44 Tg== 45 Tw== 46 UA== 47 UQ== 48 Ug== 49 Uw== 50
VA== 51 VQ== 52 Vg== 53 Vw== 54 WA== 55 WQ== 56 Wg== 57 Ww== 58 XA== 59 XQ== 60 Xg== 61 Xw== 62 YA== 63 YQ== 64 Yg== 65 Yw== 66 ZA== 67
ZQ== 68 Zg== 69 Zw== 70 aA== 71 aQ== 72 ag== 73 aw== 74 bA== 75 bQ== 76 bg== 77 bw== 78 cA== 79 cQ== 80 cg== 81 cw== 82 dA== 83 dQ== 84
dg== 85 dw== 86 eA== 87 eQ== 88 eg== 89 ew== 90 fA== 91 fQ== 92 fg== 93 oQ== 94 og== 95 ow== 96 pA== 97 pQ== 98 pg== 99 pw== 100
qA== 101 qQ== 102 qg== 103 qw== 104 rA== 105 rg== 106 rw== 107 sA== 108 sQ== 109 sg== 110 sw== 111 tA== 112 tQ== 113 tg== 114 tw== 115
uA== 116 uQ== 117 ug== 118 uw== 119 vA== 120 vQ== 121 vg== 122 vw== 123 wA== 124 wQ== 125 wg== 126 ww== 127 xA== 128 xQ== 129 xg== 130
xw== 131 yA== 132 yQ== 133 yg== 134 yw== 135 zA== 136 zQ== 137 zg== 138 zw== 139 0A== 140 0Q== 141 0g== 142 0w== 143 1A== 144 1Q== 145
1g== 146 1w== 147 2A== 148 2Q== 149 2g== 150 2w== 151 3A== 152 3Q== 153 3g== 154 3w== 155 4A== 156 4Q== 157 4g== 158 4w== 159 5A== 160
5Q== 161 5g== 162 5w== 163 6A== 164 6Q== 165 6g== 166 6w== 167 7A== 168 7Q== 169 7g== 170 7w== 171 8A== 172 8Q== 173 8g== 174 8w== 175
9A== 176 9Q== 177 9g== 178 9w== 179 +A== 180 +Q== 181 +g== 182 +w== 183 /A== 184 /Q== 185 /g== 186 /w== 187 AA== 188 AQ== 189 Ag== 190
Aw== 191 BA== 192 BQ== 193 Bg== 194 Bw== 195 CA== 196 CQ== 197 Cg== 198 Cw== 199 DA== 200 DQ== 201 Dg== 202 Dw== 203 EA== 204 EQ== 205
Eg== 206 Ew== 207 FA== 208 FQ== 209 Fg== 210 Fw== 211 GA== 212 GQ== 213 Gg== 214 Gw== 215 HA== 216 HQ== 217 Hg== 218 Hw== 219 IA== 220
fw== 221 gA== 222 gQ== 223 gg== 224 gw== 225 hA== 226 hQ== 227 hg== 228 hw== 229 iA== 230 iQ== 231 ig== 232 iw== 233 jA== 234 jQ== 235
jg== 236 jw== 237 kA== 238 kQ== 239 kg== 240 kw== 241 lA== 242 lQ== 243 lg== 244 lw== 245 mA== 246 mQ== 247 mg== 248 mw== 249 nA== 250
nQ== 251 ng== 252 nw== 253 oA== 254 rQ== 255 IHQ= 256 IGE= 257 aGU= 258 aW4= 259 cmU= 260 b24= 261 IHRoZQ== 262 ZXI= 263 IHM= 264
YXQ= 265 IHc= 266 IG8= 267 ZW4= 268 IGM= 269 aXQ= 270 aXM= 271 YW4= 272 b3I= 273 ZXM= 274 IGI= 275`
)

// Ranks of an excerpt, read as a rank file is: one token and its rank on each line
func excerpt(t *testing.T, pairs string) map[string]int {
	t.Helper()
	fields := strings.Fields(pairs)
	var file strings.Builder
	for i := 0; i+1 < len(fields); i += 2 {
		file.WriteString(fields[i] + " " + fields[i+1] + "\n")
	}
	ranks, err := ParseRanks([]byte(file.String()))
	if err != nil {
		t.Fatal(err)
	}
	return ranks
}

// The encoding of the name with the ranks of an excerpt
func encoding(t *testing.T, name, pairs string) *Encoding {
	t.Helper()
	spec, ok := Lookup(name)
	if !ok {
		t.Fatalf("no encoding is called %s", name)
	}
	enc, err := New(spec.Name, spec.Pattern, excerpt(t, pairs), spec.Specials)
	if err != nil {
		t.Fatal(err)
	}
	return enc
}

func repeat(s string, n int) string { return strings.Repeat(s, n) }

// tiktoken's tests/test_encoding.py test_simple, test_simple_repeated and test_basic_encode, for gpt2, r50k_base and p50k_base (whose
// ranks agree for these texts, as tiktoken's tests show by expecting the same ids of each)
func TestThePublishedIDsOfTheGPT2Family(t *testing.T) {
	for _, name := range []string{"gpt2", "r50k_base", "p50k_base"} {
		enc := encoding(t, name, r50kExcerpt)
		if got := enc.Encode("hello world", false); !slices.Equal(got, []int{31373, 995}) {
			t.Errorf("%s encodes hello world as %v", name, got)
		}
		if got := enc.Decode([]int{31373, 995}); got != "hello world" {
			t.Errorf("%s decodes 31373 995 as %q", name, got)
		}
		if got := enc.Encode("hello <|endoftext|>", true); !slices.Equal(got, []int{31373, 220, 50256}) {
			t.Errorf("%s encodes hello and the end of text as %v", name, got)
		}
	}
	enc := encoding(t, "gpt2", r50kExcerpt)
	for zeros, want := range map[int][]int{1: {15}, 2: {405}, 3: {830}, 4: {2388}, 5: {20483}, 6: {10535}, 7: {24598}, 8: {8269},
		9: {10535, 830}, 10: {8269, 405}, 11: {8269, 830}, 12: {8269, 2388}, 13: {8269, 20483}, 14: {8269, 10535}, 15: {8269, 24598},
		16: {25645}, 17: {8269, 10535, 830}} {
		if got := enc.Encode(repeat("0", zeros), false); !slices.Equal(got, want) {
			t.Errorf("%d zeros encode as %v, want %v", zeros, got, want)
		}
	}
	if got := enc.Encode("", false); len(got) != 0 {
		t.Errorf("nothing encodes as %v", got)
	}
}

// tiktoken's test_simple, test_simple_regex, test_basic_encode and test_encode_surrogate_pairs for cl100k_base
func TestThePublishedIDsOfCL100k(t *testing.T) {
	enc := encoding(t, "cl100k_base", cl100kExcerpt)
	nel := string(rune(0x85))
	for text, want := range map[string][]int{
		"hello world":   {15339, 1917},
		"rer":           {38149},
		"'rer":          {2351, 81},
		"today\n ":      {31213, 198, 220},
		"today\n \n":    {31213, 27907},
		"today\n  \n":   {31213, 14211},
		" " + nel + "0": {220, 126, 227, 15},
		"👍":             {9468, 239, 235},
	} {
		if got := enc.Encode(text, false); !slices.Equal(got, want) {
			t.Errorf("%q encodes as %v, want %v", text, got, want)
		}
	}
	if got := enc.Decode([]int{15339, 1917}); got != "hello world" {
		t.Errorf("15339 1917 decode as %q", got)
	}
	if got := enc.Encode("hello <|endoftext|>", true); !slices.Equal(got, []int{15339, 220, 100257}) {
		t.Errorf("hello and the end of text encode as %v", got)
	}
	ids, spans := enc.Spans("hello world", false)
	if !slices.Equal(ids, []int{15339, 1917}) || !reflect.DeepEqual(spans, [][2]int{{0, 5}, {5, 11}}) {
		t.Errorf("hello world spans %v %v", ids, spans)
	}
}

// tiktoken's test_catastrophically_repetitive: long runs of one character come back as they went in
func TestRepetitiveTextRoundTrips(t *testing.T) {
	enc := encoding(t, "cl100k_base", cl100kExcerpt)
	for _, c := range []string{"^", "0", "a", "'s", " ", "\n"} {
		big := repeat(c, 10_000)
		for _, value := range []string{big, " " + big, " " + big + "\n"} {
			if got := enc.Decode(enc.Encode(value, false)); got != value {
				t.Errorf("%q repeated to %d characters does not round trip", c, len(value))
			}
		}
	}
}

// tiktoken's test_basic_roundtrip and test_large_repeated for o200k_base, and the special tokens of o200k_harmony as tiktoken names them
func TestO200kRoundTripsAndHarmonySpecials(t *testing.T) {
	enc := encoding(t, "o200k_base", o200kExcerpt)
	for _, value := range []string{"hello", "hello ", "hello  ", " hello", " hello ", " hello  ", "hello world", "请考试我的软件！12345"} {
		if got := enc.Decode(enc.Encode(value, false)); got != value {
			t.Errorf("%q round trips as %q", value, got)
		}
	}
	if got := enc.Encode(repeat("x", 1_000_000), false); len(got) == 0 || enc.Decode(got) != repeat("x", 1_000_000) {
		t.Error("a million x do not round trip")
	}
	harmony := encoding(t, "o200k_harmony", o200kExcerpt)
	got := harmony.Encode("<|start|>user<|message|>hello<|end|>", true)
	if len(got) < 4 || got[0] != 200006 || got[len(got)-1] != 200007 || !slices.Contains(got, 200008) {
		t.Errorf("a harmony message encodes as %v", got)
	}
	if token, _ := harmony.Token(200018); token != "<|reserved_200018|>" || harmony.Size() != 201088 {
		t.Errorf("200018 decodes as %q of %d ids", token, harmony.Size())
	}
}

// tiktoken's load.py data_gym_to_mergeable_bpe_ranks on the head of GPT-2's files gives the head of r50k_base.tiktoken
func TestDataGymGivesTheRanksOfR50k(t *testing.T) {
	vocab, err := os.ReadFile(filepath.Join("testdata", "gpt2", "vocab.bpe"))
	if err != nil {
		t.Fatal(err)
	}
	encoder, err := os.ReadFile(filepath.Join("testdata", "gpt2", "encoder.json"))
	if err != nil {
		t.Fatal(err)
	}
	ranks, err := DataGym(vocab, encoder)
	if err != nil {
		t.Fatal(err)
	}
	if want := excerpt(t, r50kHead); !reflect.DeepEqual(ranks, want) {
		t.Errorf("the data-gym ranks differ from r50k_base's in %d places", len(want)-len(ranks))
	}
	broken := strings.Replace(string(encoder), `"he": 258`, `"he": 259`, 1)
	if _, err := DataGym(vocab, []byte(broken)); err == nil {
		t.Error("an encoder.json that disagrees with vocab.bpe was taken")
	}
}

func TestBytePairMergePathsAgree(t *testing.T) {
	ranks := map[string]int{"a": 0, "b": 1, "c": 2, "ab": 3, "bc": 4, "abc": 5, "aa": 6}
	for _, piece := range []string{"ab", "abc", "aab", "cab", "abcabc", "aaaa"} {
		parts := bytePairMerge(ranks, piece)
		var small [][2]int
		for i := 0; i+1 < len(parts); i++ {
			small = append(small, [2]int{parts[i].start, parts[i+1].start})
		}
		if large := bytePairMergeLarge(ranks, piece); !reflect.DeepEqual(small, large) {
			t.Fatalf("%s: %v %v", piece, small, large)
		}
	}
}

func TestRankFileErrors(t *testing.T) {
	if _, err := ParseRanks([]byte("YQ== 0\nYg==\n")); err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("%v", err)
	}
	ranks, err := ParseRanks([]byte("YQ== 0\r\nYg== 1\n\nYWI= 2\n"))
	if err != nil || !reflect.DeepEqual(ranks, map[string]int{"a": 0, "b": 1, "ab": 2}) {
		t.Fatalf("%v %v", ranks, err)
	}
}

// Every encoding's pattern compiles and its specials sit apart from its ranks
func TestEverySpecBuilds(t *testing.T) {
	for _, spec := range Specs() {
		if _, err := New(spec.Name, spec.Pattern, map[string]int{"a": 0}, spec.Specials); err != nil {
			t.Errorf("%s: %v", spec.Name, err)
		}
		if len(spec.Files) == 0 || spec.Files[0].SHA256 == "" {
			t.Errorf("%s names no file to read", spec.Name)
		}
	}
}
