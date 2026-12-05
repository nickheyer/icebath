package tokenizers

// preSplit is how a GGUF byte-level BPE vocabulary is cut before its merges: the Split regular expressions that its pre-tokenizer applies
// one after another, and whether its merges are skipped for a piece that the vocabulary has whole.
type preSplit struct {
	splits       []string
	ignoreMerges bool
}

// The split rules that pre-tokenizers share, each named for what it cuts. They come from llama.cpp's src/llama-vocab.cpp. Where llama.cpp
// rewrote a regular expression for its own engine, the original that it quotes is used.
const (
	// wordsDigits3Split cuts words with one leading non-letter, digits in runs of up to three, and English contractions in any case.
	wordsDigits3Split = `(?i:'s|'t|'re|'ve|'m|'ll|'d)|[^\r\n\p{L}\p{N}]?\p{L}+|\p{N}{1,3}| ?[^\s\p{L}\p{N}]+[\r\n]*|\s*[\r\n]+|\s+(?!\S)|\s+`
	// wordsDigitSplit is wordsDigits3Split with each digit apart.
	wordsDigitSplit = `(?i:'s|'t|'re|'ve|'m|'ll|'d)|[^\r\n\p{L}\p{N}]?\p{L}+|\p{N}| ?[^\s\p{L}\p{N}]+[\r\n]*|\s*[\r\n]+|\s+(?!\S)|\s+`
	// wordsMarksDigitSplit is wordsDigitSplit with combining marks counted as letters.
	wordsMarksDigitSplit = `(?i:'s|'t|'re|'ve|'m|'ll|'d)|[^\r\n\p{L}\p{N}]?[\p{L}\p{M}]+|\p{N}| ?[^\s\p{L}\p{M}\p{N}]+[\r\n]*|\s*[\r\n]+|` +
		`\s+(?!\S)|\s+`
	// casedWordsDigitSplit cuts a word where its case turns from upper to lower, each digit apart, without contractions.
	casedWordsDigitSplit = `[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]*[\p{Ll}\p{Lm}\p{Lo}\p{M}]+|[^\r\n\p{L}\p{N}]?` +
		`[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]+[\p{Ll}\p{Lm}\p{Lo}\p{M}]*|\p{N}| ?[^\s\p{L}\p{N}]+[\r\n/]*|\s*[\r\n]+|\s+(?!\S)|\s+`
	// casedWordsDigits3Split cuts a word where its case turns from upper to lower with its contraction, and digits in runs of up to three.
	casedWordsDigits3Split = `[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]*[\p{Ll}\p{Lm}\p{Lo}\p{M}]+(?i:'s|'t|'re|'ve|'m|'ll|'d)?|` +
		`[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]+[\p{Ll}\p{Lm}\p{Lo}\p{M}]*(?i:'s|'t|'re|'ve|'m|'ll|'d)?|\p{N}{1,3}|` +
		` ?[^\s\p{L}\p{N}]+[\r\n/]*|\s*[\r\n]+|\s+(?!\S)|\s+`
	// punctuationRunSplit cuts runs of anything but whitespace and sentence punctuation, each with one leading space.
	punctuationRunSplit = ` ?[^(\s|.,!?\x{2026}。，、।۔،)]+`
	// punctuationWordsSplit cuts a punctuation mark with the Latin word after it, words with their marks, and punctuation runs.
	punctuationWordsSplit = "[!\"#$%&'()*+,\\-./:;<=>?@\\[\\\\\\]^_`{|}~][A-Za-z]+|[^\\r\\n\\p{L}\\p{P}\\p{S}]?[\\p{L}\\p{M}]+| ?[\\p{P}\\p{S}]+[\\r\\n]*|" +
		"\\s*[\\r\\n]+|\\s+(?!\\S)|\\s+"
	// symbolRunSplit cuts runs of punctuation and the symbols $ + < = > ^ ~ |.
	symbolRunSplit = `[\p{P}\$\+<=>\^~\|]+`
)

// ggufPre maps each value that llama.cpp writes into a GGUF file's tokenizer.ggml.pre to that pre-tokenizer's split rules. The key is the
// value the file states. A file without the key is read with the rules under default, which is what llama.cpp does.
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
