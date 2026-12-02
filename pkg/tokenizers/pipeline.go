package tokenizers

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/tokenizers/pattern"
)

// The pipeline a tokenizer.json describes, of version 1.0 or 2.0: added tokens, normalizer, pre-tokenizer, model, post-processor and
// decoder
type Pipeline struct {
	normalizer normalizer
	pre        preTokenizer
	model      model
	// Each word is turned into byte level characters before the model, as tokenizer.json 2.0's byte_level BPE says
	byteLevel  bool
	post       *postProcessor
	decoder    decoder
	added      *added
	truncation *Truncation
	padding    *Padding
	roles      map[string]string
}

// The tokenizer a tokenizer.json describes
func FromJSON(data []byte) (*Pipeline, error) {
	var doc struct {
		Version       string          `json:"version"`
		Truncation    json.RawMessage `json:"truncation"`
		Padding       json.RawMessage `json:"padding"`
		AddedTokens   []AddedToken    `json:"added_tokens"`
		Normalizer    json.RawMessage `json:"normalizer"`
		PreTokenizer  json.RawMessage `json:"pre_tokenizer"`
		PostProcessor json.RawMessage `json:"post_processor"`
		Decoder       json.RawMessage `json:"decoder"`
		Model         json.RawMessage `json:"model"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("tokenizers: tokenizer.json: %w", err)
	}
	p := parser{dialect: pattern.Oniguruma}
	switch doc.Version {
	case "", "1.0":
	case "2.0":
		p.dialect = pattern.Fancy
	default:
		return nil, fmt.Errorf("tokenizers: tokenizer.json is of version %s, where 1.0 and 2.0 are the versions the format has", doc.Version)
	}
	t := &Pipeline{added: newAdded(), roles: map[string]string{}}
	var err error
	if t.normalizer, err = p.normalizer(doc.Normalizer); err != nil {
		return nil, err
	}
	if t.pre, err = p.preTokenizer(doc.PreTokenizer); err != nil {
		return nil, err
	}
	if t.model, t.byteLevel, err = parseModel(doc.Model); err != nil {
		return nil, err
	}
	if t.post, err = parsePostProcessor(doc.PostProcessor); err != nil {
		return nil, err
	}
	if t.decoder, err = p.decoder(doc.Decoder); err != nil {
		return nil, err
	}
	if t.truncation, err = parseTruncation(doc.Truncation); err != nil {
		return nil, err
	}
	if t.padding, err = parsePadding(doc.Padding); err != nil {
		return nil, err
	}
	return t, t.added.add(doc.AddedTokens, t.normalizer)
}

// Ids of a text with where each stands in it
func (t *Pipeline) Encode(s string, opts Options) (*Encoding, error) {
	e, err := t.sequence(s, opts)
	if err != nil {
		return nil, err
	}
	return t.frame([]*Encoding{e}, opts.Frame), nil
}

// Ids of a pair of texts as the pair template puts them together, the second of type 1 unless the template says otherwise
func (t *Pipeline) EncodePair(a, b string, opts Options) (*Encoding, error) {
	first, err := t.sequence(a, opts)
	if err != nil {
		return nil, err
	}
	second, err := t.sequence(b, opts)
	if err != nil {
		return nil, err
	}
	return t.frame([]*Encoding{first, second}, opts.Frame), nil
}

// Number of ids of a text
func (t *Pipeline) Count(s string, opts Options) (int, error) {
	e, err := t.Encode(s, opts)
	if err != nil {
		return 0, err
	}
	return e.Len(), nil
}

// Number of ids of a text a stretch at a time: the raw added tokens cut it before the normalizer runs, and every later step reads a
// stretch alone, knowing only whether it opens the input, so each stretch is counted on its own and one the memo knows is not counted
// again
func (t *Pipeline) Tally(s string, opts Options, memo Memo) (int, error) {
	s = strings.ToValidUTF8(s, "�")
	n := 0
	if opts.Frame && t.post != nil {
		n += t.post.added(false)
	}
	for _, p := range t.added.raw.cut(newText(s), !opts.Specials) {
		if p.fixed {
			n++
			continue
		}
		key := "pipeline|" + strconv.FormatBool(opts.Specials) + "|" + strconv.FormatBool(p.origin() == 0) + "|" + p.s
		if got, ok := memo.Get(key); ok {
			n += got
			continue
		}
		e, err := t.pieces([]piece{p}, opts)
		if err != nil {
			return 0, err
		}
		memo.Put(key, e.Len())
		n += e.Len()
	}
	return n, nil
}

// The encodings put together by the post-processor's template
func (t *Pipeline) frame(sequences []*Encoding, frame bool) *Encoding {
	if t.post == nil {
		if len(sequences) == 1 {
			return sequences[0]
		}
		return applyTemplate(defaultPair, sequences, false)
	}
	pieces := t.post.single
	if len(sequences) == 2 {
		pieces = t.post.pair
	}
	out := applyTemplate(pieces, sequences, frame)
	if t.post.trim {
		trimOffsets(out, func(id int) string { token, _ := t.Token(id); return token }, t.post.prefixSpace)
	}
	return out
}

// The tokens of one text without what the post-processor adds
func (t *Pipeline) sequence(s string, opts Options) (*Encoding, error) {
	s = strings.ToValidUTF8(s, "�")
	return t.pieces(t.added.raw.cut(newText(s), !opts.Specials), opts)
}

// The tokens of the pieces the raw added tokens cut a text into, each where it stands in the text, which decides such things as a
// prefix added at the start of the input alone
func (t *Pipeline) pieces(raw []piece, opts Options) (*Encoding, error) {
	skip := !opts.Specials
	size := 0
	for _, p := range raw {
		size += len(p.s)
	}
	var pieces []piece
	for _, p := range raw {
		if p.fixed {
			pieces = append(pieces, p)
			continue
		}
		if t.normalizer != nil {
			var err error
			if p.text, err = t.normalizer(p.text); err != nil {
				return nil, err
			}
		}
		pieces = append(pieces, t.added.cooked.cut(p.text, skip)...)
	}
	if t.pre != nil {
		var err error
		if pieces, err = t.pre(pieces); err != nil {
			return nil, err
		}
	}
	out := &Encoding{IDs: make([]int, 0, size/3+2), Offsets: make([][2]int, 0, size/3+2)}
	for _, p := range pieces {
		if p.fixed {
			at := p.spanOf(0, len(p.s))
			out.IDs = append(out.IDs, p.id)
			out.Offsets = append(out.Offsets, [2]int{at.a, at.b})
			out.Special = append(out.Special, p.special)
			continue
		}
		if p.s == "" {
			continue
		}
		word := p.text
		if t.byteLevel {
			word = word.byteLevel()
		}
		toks, err := t.model.tokenize(word.s)
		if err != nil {
			return nil, err
		}
		for _, tk := range toks {
			at := word.spanOf(tk.a, tk.b)
			out.IDs = append(out.IDs, tk.id)
			out.Offsets = append(out.Offsets, [2]int{at.a, at.b})
			out.Special = append(out.Special, false)
		}
	}
	out.TypeIDs = make([]int, len(out.IDs))
	return out, nil
}

// Text of ids, special tokens left out when skip is set
func (t *Pipeline) Decode(ids []int, skip bool) (string, error) {
	tokens := make([]string, 0, len(ids))
	for _, id := range ids {
		if token, ok := t.added.token(id); ok {
			if !skip || !token.Special {
				tokens = append(tokens, token.Content)
			}
			continue
		}
		if token, ok := t.model.token(id); ok {
			tokens = append(tokens, token)
		}
	}
	if t.decoder == nil {
		return strings.Join(tokens, " "), nil
	}
	out, err := t.decoder(tokens)
	if err != nil {
		return "", err
	}
	return strings.Join(out, ""), nil
}

// Id of a token, an added token before one of the model
func (t *Pipeline) ID(token string) (int, bool) {
	if id, ok := t.added.id(token); ok {
		return id, true
	}
	return t.model.id(token)
}

// Token of an id, an added token before one of the model
func (t *Pipeline) Token(id int) (string, bool) {
	if token, ok := t.added.token(id); ok {
		return token.Content, true
	}
	return t.model.token(id)
}

// Ids the tokenizer knows, one past the highest
func (t *Pipeline) Size() int {
	size := t.model.size()
	for _, token := range t.added.tokens {
		size = max(size, token.ID+1)
	}
	return size
}

// Special tokens by role, as the snapshot's settings name them
func (t *Pipeline) Roles() map[string]string {
	return t.roles
}

// The added tokens, in the order they were added
func (t *Pipeline) Added() []AddedToken {
	return slices.Clone(t.added.tokens)
}

// The truncation the file sets, nil for none
func (t *Pipeline) Truncation() *Truncation { return t.truncation }

// The padding the file sets, nil for none
func (t *Pipeline) Padding() *Padding { return t.padding }

// Ids of a text, or of a pair when b is given, cut to fit as the truncation says; what is cut off is in Overflowing, each part as long
// as the rest allow with stride ids of the part before repeated
func (t *Pipeline) Truncated(a string, b *string, opts Options, trunc Truncation) (*Encoding, error) {
	first, err := t.sequence(a, opts)
	if err != nil {
		return nil, err
	}
	sequences := []*Encoding{first}
	if b != nil {
		second, err := t.sequence(*b, opts)
		if err != nil {
			return nil, err
		}
		sequences = append(sequences, second)
	}
	if opts.Frame && t.post != nil {
		trunc.MaxLength = max(trunc.MaxLength-t.post.added(b != nil), 0)
	}
	if err := shorten(sequences, trunc); err != nil {
		return nil, err
	}
	return t.frame(sequences, opts.Frame), nil
}

// Ids of every text, padded as the padding says, which the file's padding stands for when nil
func (t *Pipeline) EncodeBatch(texts []string, opts Options, pad *Padding) ([]*Encoding, error) {
	out := make([]*Encoding, 0, len(texts))
	for _, s := range texts {
		e, err := t.Encode(s, opts)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	if pad == nil {
		pad = t.padding
	}
	if pad != nil {
		Pad(out, *pad)
	}
	return out, nil
}
