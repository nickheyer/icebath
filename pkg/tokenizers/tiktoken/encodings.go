package tiktoken

import (
	"fmt"
	"strings"
)

// A file an encoding's ranks are read from, at the address OpenAI publishes it with the digest it publishes for it
type File struct {
	Name   string
	URL    string
	SHA256 string
	Size   int64
}

// An encoding OpenAI publishes: how it cuts text, its special tokens and the files of its ranks
type Spec struct {
	Name    string
	Pattern string
	// Special tokens by id
	Specials map[string]int
	// One rank file, or GPT-2's vocab.bpe and encoder.json in that order
	Files []File
	// The vocabulary is GPT-2's data-gym pair rather than a rank file
	DataGym bool
	// Ids the encoding states it has, zero when it states none
	Vocab int
}

// Special tokens every encoding names its own way
const (
	EndOfText   = "<|endoftext|>"
	FIMPrefix   = "<|fim_prefix|>"
	FIMMiddle   = "<|fim_middle|>"
	FIMSuffix   = "<|fim_suffix|>"
	EndOfPrompt = "<|endofprompt|>"
)

// Split patterns, as tiktoken_ext/openai_public.py writes them
const (
	r50kPattern   = `'(?:[sdmt]|ll|ve|re)| ?\p{L}++| ?\p{N}++| ?[^\s\p{L}\p{N}]++|\s++$|\s+(?!\S)|\s`
	cl100kPattern = `'(?i:[sdmt]|ll|ve|re)|[^\r\n\p{L}\p{N}]?+\p{L}++|\p{N}{1,3}+| ?[^\s\p{L}\p{N}]++[\r\n]*+|\s++$|\s*[\r\n]|\s+(?!\S)|\s`
)

var o200kPattern = strings.Join([]string{
	`[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]*[\p{Ll}\p{Lm}\p{Lo}\p{M}]+(?i:'s|'t|'re|'ve|'m|'ll|'d)?`,
	`[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]+[\p{Ll}\p{Lm}\p{Lo}\p{M}]*(?i:'s|'t|'re|'ve|'m|'ll|'d)?`,
	`\p{N}{1,3}`,
	` ?[^\s\p{L}\p{N}]+[\r\n/]*`,
	`\s*[\r\n]+`,
	`\s+(?!\S)`,
	`\s+`,
}, "|")

// The rank files OpenAI publishes, each with the sha256 tiktoken checks it against and its length in bytes
var (
	r50kFile    = File{Name: "r50k_base.tiktoken", URL: "https://openaipublic.blob.core.windows.net/encodings/r50k_base.tiktoken", SHA256: "306cd27f03c1a714eca7108e03d66b7dc042abe8c258b44c199a7ed9838dd930", Size: 835554}
	p50kFile    = File{Name: "p50k_base.tiktoken", URL: "https://openaipublic.blob.core.windows.net/encodings/p50k_base.tiktoken", SHA256: "94b5ca7dff4d00767bc256fdd1b27e5b17361d7b8a5f968547f9f23eb70d2069", Size: 836186}
	cl100kFile  = File{Name: "cl100k_base.tiktoken", URL: "https://openaipublic.blob.core.windows.net/encodings/cl100k_base.tiktoken", SHA256: "223921b76ee99bde995b7ff738513eef100fb51d18c93597a113bcffe865b2a7", Size: 1681126}
	o200kFile   = File{Name: "o200k_base.tiktoken", URL: "https://openaipublic.blob.core.windows.net/encodings/o200k_base.tiktoken", SHA256: "446a9538cb6c348e3516120d7c08b09f57c36495e2acfffe59a5bf8b0cfb1a2d", Size: 3613922}
	vocabFile   = File{Name: "vocab.bpe", URL: "https://openaipublic.blob.core.windows.net/gpt-2/encodings/main/vocab.bpe", SHA256: "1ce1664773c50f3e0cc8842619a93edc4624525b728b188a9e0be33b7726adc5", Size: 456318}
	encoderFile = File{Name: "encoder.json", URL: "https://openaipublic.blob.core.windows.net/gpt-2/encodings/main/encoder.json", SHA256: "196139668be63f3b5d6574427317ae82f612a97c5d1cdaf36ed2256dbf636783", Size: 1042301}
)

// Every encoding OpenAI's models use, in the order tiktoken lists them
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
		{Name: "gpt2", Pattern: r50kPattern, Specials: map[string]int{EndOfText: 50256}, Files: []File{vocabFile, encoderFile}, DataGym: true,
			Vocab: 50257},
		{Name: "r50k_base", Pattern: r50kPattern, Specials: map[string]int{EndOfText: 50256}, Files: []File{r50kFile}, Vocab: 50257},
		{Name: "p50k_base", Pattern: r50kPattern, Specials: map[string]int{EndOfText: 50256}, Files: []File{p50kFile}, Vocab: 50281},
		{Name: "p50k_edit", Pattern: r50kPattern, Specials: map[string]int{EndOfText: 50256, FIMPrefix: 50281, FIMMiddle: 50282, FIMSuffix: 50283},
			Files: []File{p50kFile}},
		{Name: "cl100k_base", Pattern: cl100kPattern, Specials: map[string]int{EndOfText: 100257, FIMPrefix: 100258, FIMMiddle: 100259,
			FIMSuffix: 100260, EndOfPrompt: 100276}, Files: []File{cl100kFile}},
		{Name: "o200k_base", Pattern: o200kPattern, Specials: map[string]int{EndOfText: 199999, EndOfPrompt: 200018}, Files: []File{o200kFile}},
		{Name: "o200k_harmony", Pattern: o200kPattern, Specials: harmony, Files: []File{o200kFile}},
	}
}

// The spec of an encoding by name
func Lookup(name string) (Spec, bool) {
	for _, spec := range Specs() {
		if spec.Name == name {
			return spec, true
		}
	}
	return Spec{}, false
}

// The encoding a spec makes of the contents of its files, given in the order Files names them
func Build(spec Spec, contents [][]byte) (*Encoding, error) {
	if len(contents) != len(spec.Files) {
		return nil, fmt.Errorf("tiktoken: %s is read from %d files, and %d were given", spec.Name, len(spec.Files), len(contents))
	}
	var ranks map[string]int
	var err error
	if spec.DataGym {
		ranks, err = DataGym(contents[0], contents[1])
	} else {
		ranks, err = ParseRanks(contents[0])
	}
	if err != nil {
		return nil, fmt.Errorf("%w in %s", err, spec.Files[0].Name)
	}
	enc, err := New(spec.Name, spec.Pattern, ranks, spec.Specials)
	if err != nil {
		return nil, err
	}
	if spec.Vocab > 0 && enc.Size() != spec.Vocab {
		return nil, fmt.Errorf("tiktoken: %s has %d ids where it states %d", spec.Name, enc.Size(), spec.Vocab)
	}
	return enc, nil
}
