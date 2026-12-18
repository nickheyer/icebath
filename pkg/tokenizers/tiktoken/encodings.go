package tiktoken

import "fmt"

// File describes a published tiktoken rank file with its source URL, SHA-256 digest, and byte size.
type File struct {
	Name   string
	URL    string
	SHA256 string
	Size   int64
}

// Spec defines a tiktoken encoding: split pattern, special tokens, rank files, and optional metadata.
type Spec struct {
	Name    string
	Pattern string
	// Specials maps each special token to its id.
	Specials map[string]int
	// Files lists the encoding's rank file.
	Files []File
	// Vocab is the expected vocabulary size, or 0 if unspecified.
	Vocab int
	// Cookbook stores the OpenAI cookbook chat-counting token offsets for tool definitions (func init, prop init, per prop, enum init, per enum item, func end), or nil if unspecified.
	Cookbook *[6]int
}

// Common special token strings.
const (
	EndOfText   = "<|endoftext|>"
	FIMPrefix   = "<|fim_prefix|>"
	FIMMiddle   = "<|fim_middle|>"
	FIMSuffix   = "<|fim_suffix|>"
	EndOfPrompt = "<|endofprompt|>"
)

// Split patterns matching tiktoken_ext/openai_public.py.
const (
	r50kPattern   = `'(?:[sdmt]|ll|ve|re)| ?\p{L}++| ?\p{N}++| ?[^\s\p{L}\p{N}]++|\s++$|\s+(?!\S)|\s`
	cl100kPattern = `'(?i:[sdmt]|ll|ve|re)|[^\r\n\p{L}\p{N}]?+\p{L}++|\p{N}{1,3}+| ?[^\s\p{L}\p{N}]++[\r\n]*+|\s++$|\s*[\r\n]|\s+(?!\S)|\s`
)

// o200kPattern is the o200k split pattern with one alternative per line.
const o200kPattern = `[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]*[\p{Ll}\p{Lm}\p{Lo}\p{M}]+(?i:'s|'t|'re|'ve|'m|'ll|'d)?` + "|" +
	`[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]+[\p{Ll}\p{Lm}\p{Lo}\p{M}]*(?i:'s|'t|'re|'ve|'m|'ll|'d)?` + "|" +
	`\p{N}{1,3}` + "|" +
	` ?[^\s\p{L}\p{N}]+[\r\n/]*` + "|" +
	`\s*[\r\n]+` + "|" +
	`\s+(?!\S)` + "|" +
	`\s+`

// Published rank files with their SHA-256 checksums and byte sizes.
var (
	r50kFile   = File{Name: "r50k_base.tiktoken", URL: "https://openaipublic.blob.core.windows.net/encodings/r50k_base.tiktoken", SHA256: "306cd27f03c1a714eca7108e03d66b7dc042abe8c258b44c199a7ed9838dd930", Size: 835554}
	p50kFile   = File{Name: "p50k_base.tiktoken", URL: "https://openaipublic.blob.core.windows.net/encodings/p50k_base.tiktoken", SHA256: "94b5ca7dff4d00767bc256fdd1b27e5b17361d7b8a5f968547f9f23eb70d2069", Size: 836186}
	cl100kFile = File{Name: "cl100k_base.tiktoken", URL: "https://openaipublic.blob.core.windows.net/encodings/cl100k_base.tiktoken", SHA256: "223921b76ee99bde995b7ff738513eef100fb51d18c93597a113bcffe865b2a7", Size: 1681126}
	o200kFile  = File{Name: "o200k_base.tiktoken", URL: "https://openaipublic.blob.core.windows.net/encodings/o200k_base.tiktoken", SHA256: "446a9538cb6c348e3516120d7c08b09f57c36495e2acfffe59a5bf8b0cfb1a2d", Size: 3613922}
)

// Specs returns all supported tiktoken encoding specifications.
func Specs() []Spec {
	harmony := map[string]int{EndOfText: 199999, EndOfPrompt: 200018, "<|startoftext|>": 199998, "<|return|>": 200002, "<|constrain|>": 200003,
		"<|channel|>": 200005, "<|start|>": 200006, "<|end|>": 200007, "<|message|>": 200008, "<|call|>": 200012}
	for _, id := range []int{200000, 200001, 200004, 200009, 200010, 200011} {
		harmony[fmt.Sprintf("<|reserved_%d|>", id)] = id
	}
	for id := 200013; id < 201088; id++ {
		harmony[fmt.Sprintf("<|reserved_%d|>", id)] = id
	}
	return []Spec{
		{Name: "r50k_base", Pattern: r50kPattern, Specials: map[string]int{EndOfText: 50256}, Files: []File{r50kFile}, Vocab: 50257},
		{Name: "p50k_base", Pattern: r50kPattern, Specials: map[string]int{EndOfText: 50256}, Files: []File{p50kFile}, Vocab: 50281},
		{Name: "p50k_edit", Pattern: r50kPattern, Specials: map[string]int{EndOfText: 50256, FIMPrefix: 50281, FIMMiddle: 50282, FIMSuffix: 50283},
			Files: []File{p50kFile}},
		{Name: "cl100k_base", Pattern: cl100kPattern, Specials: map[string]int{EndOfText: 100257, FIMPrefix: 100258, FIMMiddle: 100259,
			FIMSuffix: 100260, EndOfPrompt: 100276}, Files: []File{cl100kFile}, Cookbook: &[6]int{10, 3, 3, -3, 3, 12}},
		{Name: "o200k_base", Pattern: o200kPattern, Specials: map[string]int{EndOfText: 199999, EndOfPrompt: 200018}, Files: []File{o200kFile},
			Cookbook: &[6]int{7, 3, 3, -3, 3, 12}},
		{Name: "o200k_harmony", Pattern: o200kPattern, Specials: harmony, Files: []File{o200kFile}},
	}
}

// Lookup returns the Spec for the named encoding.
func Lookup(name string) (Spec, bool) {
	for _, spec := range Specs() {
		if spec.Name == name {
			return spec, true
		}
	}
	return Spec{}, false
}

// Build constructs an Encoding from a Spec and its rank file contents in Files order.
func Build(spec Spec, contents [][]byte) (*Encoding, error) {
	if len(contents) != len(spec.Files) {
		return nil, fmt.Errorf("tiktoken: %s expects %d files, got %d", spec.Name, len(spec.Files), len(contents))
	}
	ranks, err := ParseRanks(contents[0])
	if err != nil {
		return nil, fmt.Errorf("%w in %s", err, spec.Files[0].Name)
	}
	enc, err := New(spec.Name, spec.Pattern, ranks, spec.Specials)
	if err != nil {
		return nil, err
	}
	if spec.Vocab > 0 && enc.Size() != spec.Vocab {
		return nil, fmt.Errorf("tiktoken: %s has %d IDs, expected %d", spec.Name, enc.Size(), spec.Vocab)
	}
	return enc, nil
}
