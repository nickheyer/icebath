package tokenizers

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/tokenizers/pattern"
)

// Pipeline executes a tokenizer.json 1.0 or 2.0 tokenization pipeline (normalizer, pre-tokenizer, model, post-processor, decoder).
type Pipeline struct {
	normalizer normalizer
	pre        preTokenizer
	model      model
	// byteLevel converts words to byte-level characters before the model (tokenizer.json 2.0 byte_level BPE).
	byteLevel bool
	post      *postProcessor
	decoder   decoder
	added     *added
	roles     map[string]string
}

// FromJSON parses a tokenizer.json pipeline (version 1.0 or 2.0).
func FromJSON(data []byte) (*Pipeline, error) {
	var doc struct {
		Version       string          `json:"version"`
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
		return nil, fmt.Errorf("tokenizers: unsupported tokenizer.json version %q (expected 1.0 or 2.0)", doc.Version)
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
	return t, t.added.add(doc.AddedTokens, t.normalizer)
}

// Encode tokenizes s and returns its IDs and byte offsets.
func (t *Pipeline) Encode(s string, opts Options) (*Encoding, error) {
	e, err := t.sequence(s, opts)
	if err != nil {
		return nil, err
	}
	return t.frame(e, opts.Frame), nil
}

// Count returns the number of token IDs produced for s.
func (t *Pipeline) Count(s string, opts Options) (int, error) {
	e, err := t.Encode(s, opts)
	if err != nil {
		return 0, err
	}
	return e.Len(), nil
}

// Tally counts token IDs for s by splitting on raw added tokens and memoizing each non-fixed segment by start-of-input status.
func (t *Pipeline) Tally(s string, opts Options, memo Memo) (int, error) {
	s = strings.ToValidUTF8(s, "�")
	n := 0
	if opts.Frame && t.post != nil {
		n += t.post.added()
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

// frame lays the encoded sequence e out by the post-processor's single-sequence template.
func (t *Pipeline) frame(e *Encoding, frame bool) *Encoding {
	if t.post == nil {
		return e
	}
	out := applyTemplate(t.post.single, e, frame)
	if t.post.trim {
		trimOffsets(out, func(id int) string { token, _ := t.Token(id); return token }, t.post.prefixSpace)
	}
	return out
}

// sequence encodes s without post-processing framing.
func (t *Pipeline) sequence(s string, opts Options) (*Encoding, error) {
	s = strings.ToValidUTF8(s, "�")
	return t.pieces(t.added.raw.cut(newText(s), !opts.Specials), opts)
}

// pieces normalizes, pre-tokenizes, and tokenizes raw added-token segments into an Encoding.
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

// Decode converts token IDs back to text, omitting special tokens when skip is true.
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

// ID returns the ID for token, checking added tokens before the base model.
func (t *Pipeline) ID(token string) (int, bool) {
	if id, ok := t.added.id(token); ok {
		return id, true
	}
	return t.model.id(token)
}

// Token returns the string for id, checking added tokens before the base model.
func (t *Pipeline) Token(id int) (string, bool) {
	if token, ok := t.added.token(id); ok {
		return token.Content, true
	}
	return t.model.token(id)
}

// Size returns one past the highest known token ID.
func (t *Pipeline) Size() int {
	size := t.model.size()
	for _, token := range t.added.tokens {
		size = max(size, token.ID+1)
	}
	return size
}

// Roles returns special tokens mapped by role name.
func (t *Pipeline) Roles() map[string]string {
	return t.roles
}
