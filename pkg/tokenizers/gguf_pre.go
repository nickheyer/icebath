package tokenizers

// preSplit defines the Split regexes and ignore_merges behavior for a GGUF byte-level BPE pre-tokenizer.
type preSplit struct {
	splits       []string
	ignoreMerges bool
}

// Shared pre-tokenizer split patterns derived from llama.cpp's src/llama-vocab.cpp.
const (
	// wordsDigits3Split splits words with one leading non-letter, up to 3 digits, and English contractions.
	wordsDigits3Split = `(?i:'s|'t|'re|'ve|'m|'ll|'d)|[^\r\n\p{L}\p{N}]?\p{L}+|\p{N}{1,3}| ?[^\s\p{L}\p{N}]+[\r\n]*|\s*[\r\n]+|\s+(?!\S)|\s+`
	// wordsDigitSplit splits like wordsDigits3Split but matches single digits.
	wordsDigitSplit = `(?i:'s|'t|'re|'ve|'m|'ll|'d)|[^\r\n\p{L}\p{N}]?\p{L}+|\p{N}| ?[^\s\p{L}\p{N}]+[\r\n]*|\s*[\r\n]+|\s+(?!\S)|\s+`
	// wordsMarksDigitSplit splits like wordsDigitSplit while including combining marks with letters.
	wordsMarksDigitSplit = `(?i:'s|'t|'re|'ve|'m|'ll|'d)|[^\r\n\p{L}\p{N}]?[\p{L}\p{M}]+|\p{N}| ?[^\s\p{L}\p{M}\p{N}]+[\r\n]*|\s*[\r\n]+|` +
		`\s+(?!\S)|\s+`
	// casedWordsDigitSplit splits camelCase transitions and single digits without contraction handling.
	casedWordsDigitSplit = `[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]*[\p{Ll}\p{Lm}\p{Lo}\p{M}]+|[^\r\n\p{L}\p{N}]?` +
		`[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]+[\p{Ll}\p{Lm}\p{Lo}\p{M}]*|\p{N}| ?[^\s\p{L}\p{N}]+[\r\n/]*|\s*[\r\n]+|\s+(?!\S)|\s+`
	// casedWordsDigits3Split splits camelCase transitions with contractions and up to 3 digits.
	casedWordsDigits3Split = `[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]*[\p{Ll}\p{Lm}\p{Lo}\p{M}]+(?i:'s|'t|'re|'ve|'m|'ll|'d)?|` +
		`[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]+[\p{Ll}\p{Lm}\p{Lo}\p{M}]*(?i:'s|'t|'re|'ve|'m|'ll|'d)?|\p{N}{1,3}|` +
		` ?[^\s\p{L}\p{N}]+[\r\n/]*|\s*[\r\n]+|\s+(?!\S)|\s+`
	// punctuationRunSplit splits runs excluding whitespace and sentence punctuation, preserving one leading space.
	punctuationRunSplit = ` ?[^(\s|.,!?\x{2026}。，、।۔،)]+`
	// punctuationWordsSplit splits punctuation-prefixed Latin words, words with marks, and punctuation runs.
	punctuationWordsSplit = "[!\"#$%&'()*+,\\-./:;<=>?@\\[\\\\\\]^_`{|}~][A-Za-z]+|[^\\r\\n\\p{L}\\p{P}\\p{S}]?[\\p{L}\\p{M}]+| ?[\\p{P}\\p{S}]+[\\r\\n]*|" +
		"\\s*[\\r\\n]+|\\s+(?!\\S)|\\s+"
	// symbolRunSplit splits runs of punctuation and math/logic symbols.
	symbolRunSplit = `[\p{P}\$\+<=>\^~\|]+`
)

// ggufPre maps tokenizer.ggml.pre names from llama.cpp to their split rules, defaulting to "default" when unset.
var ggufPre = func() map[string]preSplit {
	out := map[string]preSplit{}
	set := func(split preSplit, stated ...string) {
		for _, value := range stated {
			out[value] = split
		}
	}
	set(preSplit{splits: []string{wordsDigits3Split}, ignoreMerges: true}, "llama3", "llama-v3", "llama-bpe", "falcon3", "falcon-h1",
		"midm-2.0", "jina-v5-nano", "lfm2", "glm4", "glm5")
	set(preSplit{splits: []string{wordsDigits3Split}}, "dbrx", "smaug-bpe", "chatglm-bpe")
	set(preSplit{splits: []string{wordsDigitSplit}}, "qwen2", "deepseek-r1-qwen", "kormo", "f2llmv2", "domyn-edge", "megrez", "stablelm2")
	set(preSplit{splits: []string{wordsMarksDigitSplit}}, "qwen35")
	set(preSplit{splits: []string{ByteLevelSplit}}, "gpt-2", "phi-2", "jina-es", "jina-de", "gigachat", "jina-v2-es", "jina-v2-de", "a.x-4.0",
		"mellum", "modern-bert", "jina-v1-en", "jina-v2-code", "roberta-bpe", "mpt", "olmo", "jais", "exaone4")
	set(preSplit{splits: []string{`\p{N}`, ByteLevelSplit}}, "starcoder", "refact", "command-r", "smollm", "codeshell", "exaone", "minerva-7b")
	set(preSplit{splits: []string{symbolRunSplit, ByteLevelSplit, `[0-9][0-9][0-9]`}}, "falcon")
	set(preSplit{splits: []string{symbolRunSplit, ByteLevelSplit, `\p{N}+`, `[0-9][0-9][0-9]`}}, "default")
	set(preSplit{splits: []string{`[\r\n]`, `\s?\p{L}+`, `\s?\p{P}+`, `[一-龥ࠀ-一가-퟿]+`, `\p{N}`}}, "deepseek-coder")
	set(preSplit{splits: []string{`\p{N}{1,3}`, `[一-龥぀-ゟ゠-ヿ]+`, punctuationWordsSplit}}, "deepseek-v3")
	set(preSplit{splits: []string{casedWordsDigitSplit}, ignoreMerges: true}, "tekken", "pixtral")
	set(preSplit{splits: []string{casedWordsDigits3Split}}, "gpt-4o", "llama4", "kanana2", "talkie", "inkling2")
	set(preSplit{splits: []string{punctuationRunSplit}}, "bloom", "poro-chat", "gpt3-finnish")
	set(preSplit{splits: []string{punctuationRunSplit, `\p{N}`}}, "viking")
	set(preSplit{splits: []string{`\p{N}{1,3}`, `(?i:'s|'t|'re|'ve|'m|'ll|'d)|[^\r\n\p{L}\p{N}]?\p{L}+|\p{N}+| ?[^\s\p{L}\p{N}]+[\r\n]*|\s*[\r\n]+|` +
		`\s+(?!\S)|\s+`}, ignoreMerges: true}, "minicpm5")
	set(preSplit{splits: []string{`<sentinel:[0-9]+>`, `(IMGIMG)((A|B|C|D|E|F|G|H|I){1,4})Z`, `([\t\n]|    |  )`, `\p{N}`, `[\p{P}!-/:-@\[-` +
		"`" + `{-~]`, ByteLevelSplit}}, "chameleon")
	return out
}()
