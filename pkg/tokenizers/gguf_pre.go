package tokenizers

// How a GGUF gpt2 vocabulary is cut before its merges: the Split regular expressions of the Hugging Face tokenizer its pre-tokenizer name
// stands for, applied one after another, and the switches llama.cpp sets for it. Read from llama.cpp's src/llama-vocab.cpp, where a
// regular expression llama.cpp rewrote for its own engine is taken as the original it quotes from the model's tokenizer.json
type preSplit struct {
	splits       []string
	ignoreMerges bool
	addBOS       bool
}

const (
	llama3Split = `(?i:'s|'t|'re|'ve|'m|'ll|'d)|[^\r\n\p{L}\p{N}]?\p{L}+|\p{N}{1,3}| ?[^\s\p{L}\p{N}]+[\r\n]*|\s*[\r\n]+|\s+(?!\S)|\s+`
	qwen2Split  = `(?i:'s|'t|'re|'ve|'m|'ll|'d)|[^\r\n\p{L}\p{N}]?\p{L}+|\p{N}| ?[^\s\p{L}\p{N}]+[\r\n]*|\s*[\r\n]+|\s+(?!\S)|\s+`
	qwen35Split = `(?i:'s|'t|'re|'ve|'m|'ll|'d)|[^\r\n\p{L}\p{N}]?[\p{L}\p{M}]+|\p{N}| ?[^\s\p{L}\p{M}\p{N}]+[\r\n]*|\s*[\r\n]+|\s+(?!\S)|\s+`
	tekkenSplit = `[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]*[\p{Ll}\p{Lm}\p{Lo}\p{M}]+|[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]+` +
		`[\p{Ll}\p{Lm}\p{Lo}\p{M}]*|\p{N}| ?[^\s\p{L}\p{N}]+[\r\n/]*|\s*[\r\n]+|\s+(?!\S)|\s+`
	o200kSplit = `[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]*[\p{Ll}\p{Lm}\p{Lo}\p{M}]+(?i:'s|'t|'re|'ve|'m|'ll|'d)?|` +
		`[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]+[\p{Ll}\p{Lm}\p{Lo}\p{M}]*(?i:'s|'t|'re|'ve|'m|'ll|'d)?|\p{N}{1,3}| ?[^\s\p{L}\p{N}]+[\r\n/]*|` +
		`\s*[\r\n]+|\s+(?!\S)|\s+`
	bloomSplit    = ` ?[^(\s|.,!?\x{2026}。，、।۔،)]+`
	deepseekWords = "[!\"#$%&'()*+,\\-./:;<=>?@\\[\\\\\\]^_`{|}~][A-Za-z]+|[^\\r\\n\\p{L}\\p{P}\\p{S}]?[\\p{L}\\p{M}]+| ?[\\p{P}\\p{S}]+[\\r\\n]*|" +
		"\\s*[\\r\\n]+|\\s+(?!\\S)|\\s+"
)

var ggufPre = func() map[string]preSplit {
	out := map[string]preSplit{}
	set := func(split preSplit, names ...string) {
		for _, name := range names {
			out[name] = split
		}
	}
	set(preSplit{splits: []string{llama3Split}, ignoreMerges: true, addBOS: true}, "llama3", "llama-v3", "llama-bpe", "falcon3", "falcon-h1",
		"midm-2.0", "jina-v5-nano", "lfm2")
	set(preSplit{splits: []string{llama3Split}}, "dbrx", "smaug-bpe", "chatglm-bpe")
	set(preSplit{splits: []string{llama3Split}, ignoreMerges: true}, "glm4", "glm5")
	set(preSplit{splits: []string{qwen2Split}}, "qwen2", "deepseek-r1-qwen", "kormo", "f2llmv2", "domyn-edge", "megrez", "stablelm2")
	set(preSplit{splits: []string{qwen35Split}}, "qwen35")
	set(preSplit{splits: []string{GPT2Split}}, "gpt-2", "phi-2", "jina-es", "jina-de", "gigachat", "jina-v2-es", "jina-v2-de", "a.x-4.0", "mellum",
		"modern-bert", "jina-v1-en", "jina-v2-code", "roberta-bpe", "mpt", "olmo", "jais", "exaone4")
	set(preSplit{splits: []string{`\p{N}`, GPT2Split}}, "starcoder", "refact", "command-r", "smollm", "codeshell", "exaone", "minerva-7b")
	set(preSplit{splits: []string{`[\p{P}\$\+<=>\^~\|]+`, GPT2Split, `[0-9][0-9][0-9]`}}, "falcon")
	set(preSplit{splits: []string{`[\p{P}\$\+<=>\^~\|]+`, GPT2Split, `\p{N}+`, `[0-9][0-9][0-9]`}}, "default")
	set(preSplit{splits: []string{`[\r\n]`, `\s?\p{L}+`, `\s?\p{P}+`, `[一-龥ࠀ-一가-퟿]+`, `\p{N}`}}, "deepseek-coder")
	set(preSplit{splits: []string{`\p{N}{1,3}`, `[一-龥぀-ゟ゠-ヿ]+`, deepseekWords}}, "deepseek-v3")
	set(preSplit{splits: []string{tekkenSplit}, ignoreMerges: true, addBOS: true}, "tekken", "pixtral")
	set(preSplit{splits: []string{o200kSplit}}, "gpt-4o", "llama4", "kanana2", "talkie", "inkling2")
	set(preSplit{splits: []string{bloomSplit}}, "bloom", "poro-chat", "gpt3-finnish")
	set(preSplit{splits: []string{bloomSplit, `\p{N}`}}, "viking")
	set(preSplit{splits: []string{`\p{N}{1,3}`, `(?i:'s|'t|'re|'ve|'m|'ll|'d)|[^\r\n\p{L}\p{N}]?\p{L}+|\p{N}+| ?[^\s\p{L}\p{N}]+[\r\n]*|\s*[\r\n]+|` +
		`\s+(?!\S)|\s+`}, ignoreMerges: true}, "minicpm5")
	set(preSplit{splits: []string{`<sentinel:[0-9]+>`, `(IMGIMG)((A|B|C|D|E|F|G|H|I){1,4})Z`, `([\t\n]|    |  )`, `\p{N}`, `[\p{P}!-/:-@\[-` +
		"`" + `{-~]`, GPT2Split}, addBOS: true}, "chameleon")
	return out
}()
