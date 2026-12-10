// Package tokenizers encodes and decodes text using Hugging Face tokenizer.json pipelines, snapshot configs
// (vocab.json/merges.txt, vocab.txt, SentencePiece, tiktoken, tekken.json), and GGUF embedded tokenizers.
package tokenizers

// Tokenizer encodes text to token IDs, decodes IDs back to text, and exposes vocabulary metadata.
type Tokenizer interface {
	// Encode tokenizes text and returns IDs with input byte offsets.
	Encode(text string, opts Options) (*Encoding, error)
	// Count returns the number of token IDs Encode would produce.
	Count(text string, opts Options) (int, error)
	// Decode converts token IDs back to text, omitting special tokens when skip is true.
	Decode(ids []int, skip bool) (string, error)
	// ID returns the vocabulary ID for token, including added and special tokens.
	ID(token string) (int, bool)
	// Token returns the vocabulary string for id.
	Token(id int) (string, bool)
	// Size returns one past the highest token ID in the vocabulary.
	Size() int
	// Roles returns special token strings keyed by role (bos, eos, unk, pad, etc.).
	Roles() map[string]string
}

// Memo caches token counts for text segments across incremental counting calls.
type Memo interface {
	Get(key string) (int, bool)
	Put(key string, n int)
}

// Stretcher counts tokens across independently memoized text segments separated by raw added tokens.
type Stretcher interface {
	// Tally returns the token count for text, reusing cached segment counts from memo.
	Tally(text string, opts Options, memo Memo) (int, error)
}

// Options controls special-token matching and sequence framing during Encode and Count.
type Options struct {
	// Specials enables matching special tokens in input text; when false, they are tokenized as plain text.
	Specials bool
	// Frame adds post-processor framing tokens (such as BOS/EOS) around the encoded sequence.
	Frame bool
}

// Encoding stores token IDs and per-token metadata produced by Encode.
type Encoding struct {
	IDs []int
	// Offsets stores input byte [start, end] ranges per token, or empty spans at insertion points for added tokens.
	Offsets [][2]int
	// Special reports whether each token is a special or added framing token.
	Special []bool
	// TypeIDs identifies the segment index for each token (0 for single sequences or the first sequence in a pair).
	TypeIDs []int
	// Attention marks real tokens with 1 and padding tokens with 0, or is nil if unpadded.
	Attention []int
	// Overflowing stores truncated segments when truncation is applied.
	Overflowing []*Encoding
}

// Len returns the number of token IDs.
func (e *Encoding) Len() int { return len(e.IDs) }

// Prefix returns the byte length of the longest input prefix fully covered by the first n tokens.
func (e *Encoding) Prefix(n int) int {
	end := 0
	for i := 0; i < len(e.IDs) && i < n; i++ {
		end = max(end, e.Offsets[i][1])
	}
	return end
}

// Suffix returns the starting byte offset of the last n tokens in an input of length bytes.
func (e *Encoding) Suffix(n int, length int) int {
	start := length
	for i := len(e.IDs) - 1; i >= 0 && i >= len(e.IDs)-n; i-- {
		if e.Offsets[i][0] < e.Offsets[i][1] {
			start = min(start, e.Offsets[i][0])
		}
	}
	return start
}

// plain wraps ids into an Encoding with zeroed offsets.
func plain(ids []int, special []bool) *Encoding {
	e := &Encoding{IDs: ids, Offsets: make([][2]int, len(ids)), Special: special, TypeIDs: make([]int, len(ids))}
	if e.Special == nil {
		e.Special = make([]bool, len(ids))
	}
	return e
}
