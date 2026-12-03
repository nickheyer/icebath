// Package tokenizers counts and makes the tokens of a text exactly as a model's own tokenizer does, in Go: the Hugging Face tokenizer.json
// pipeline of either version, the files a model snapshot ships instead (vocab.json with merges.txt, vocab.txt, SentencePiece models,
// tiktoken rank files, Mistral's tekken.json), and the tokenizer a GGUF model file carries
package tokenizers

// What every tokenizer does, whichever family it is of
type Tokenizer interface {
	// Ids of a text with where each stands in it
	Encode(text string, opts Options) (*Encoding, error)
	// Number of ids of a text, as Encode gives them
	Count(text string, opts Options) (int, error)
	// Text of ids, special tokens left out when skip is set
	Decode(ids []int, skip bool) (string, error)
	// Id of a token as the vocabulary writes it, added and special tokens among them
	ID(token string) (int, bool)
	// Token of an id as the vocabulary writes it
	Token(id int) (string, bool)
	// Ids the tokenizer knows, one past the highest
	Size() int
	// Special tokens by role, such as bos, eos, unk and pad, as the tokenizer's files name them
	Roles() map[string]string
}

// Where counts of stretches of text are kept between calls, so a text that grows, such as a session's messages, is counted only where it changed
type Memo interface {
	Get(key string) (int, bool)
	Put(key string, n int)
}

// A tokenizer that counts a text a stretch at a time: the tokens it cuts out of a text before anything else reads it make stretches
// counted on their own, so a stretch counted before is taken from the memo
type Stretcher interface {
	// Number of ids of a text, as Count gives it
	Tally(text string, opts Options, memo Memo) (int, error)
}

// How a text is encoded
type Options struct {
	// Special tokens written in the text are read as themselves, as a chat template's rendering is; otherwise they are read as text
	Specials bool
	// What the tokenizer puts around a sequence is added, such as a start token
	Frame bool
}

// The ids of a text and what is known of each
type Encoding struct {
	IDs []int
	// Byte range of the text each id stands for; empty at where a token the tokenizer added stands
	Offsets [][2]int
	// Whether each id is a special token: one the tokenizer added around the text, or a special token read in it
	Special []bool
	// Sequence each id belongs to under a pair template, 0 for the first
	TypeIDs []int
	// Whether each id is one the model attends to, 0 for padding; nil when nothing was padded
	Attention []int
	// What truncation cut off, each part its own encoding
	Overflowing []*Encoding
}

// Number of ids
func (e *Encoding) Len() int { return len(e.IDs) }

// Byte length of the longest start of the text the first n ids stand for whole
func (e *Encoding) Prefix(n int) int {
	end := 0
	for i := 0; i < len(e.IDs) && i < n; i++ {
		end = max(end, e.Offsets[i][1])
	}
	return end
}

// Byte offset where the last n ids of the text start
func (e *Encoding) Suffix(n int, length int) int {
	start := length
	for i := len(e.IDs) - 1; i >= 0 && i >= len(e.IDs)-n; i-- {
		if e.Offsets[i][0] < e.Offsets[i][1] {
			start = min(start, e.Offsets[i][0])
		}
	}
	return start
}

// The encoding of a sequence of ids with nothing known of where they stand
func plain(ids []int, special []bool) *Encoding {
	e := &Encoding{IDs: ids, Offsets: make([][2]int, len(ids)), Special: special, TypeIDs: make([]int, len(ids))}
	if e.Special == nil {
		e.Special = make([]bool, len(ids))
	}
	return e
}
