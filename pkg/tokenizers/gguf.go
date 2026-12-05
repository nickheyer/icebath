package tokenizers

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/tokenizers/sentencepiece"
)

// The metadata of a GGUF model file: every key of its header with its value, read without its tensors (ggml's docs/gguf.md)
type GGUF struct {
	Version int
	Meta    map[string]any
}

// Value types of GGUF metadata
const (
	ggufUint8 = iota
	ggufInt8
	ggufUint16
	ggufInt16
	ggufUint32
	ggufInt32
	ggufFloat32
	ggufBool
	ggufString
	ggufArray
	ggufUint64
	ggufInt64
	ggufFloat64
)

// Reads the header of a GGUF file
func ReadGGUFFile(path string) (*GGUF, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("tokenizers: %w", err)
	}
	defer f.Close()
	g, err := ReadGGUF(bufio.NewReaderSize(f, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%w in %s", err, path)
	}
	return g, nil
}

// Reads the header of a GGUF stream, its metadata whole
func ReadGGUF(r io.Reader) (*GGUF, error) {
	var magic [4]byte
	if _, err := io.ReadFull(r, magic[:]); err != nil {
		return nil, fmt.Errorf("tokenizers: the file is too short for a GGUF header: %w", err)
	}
	if string(magic[:]) != "GGUF" {
		return nil, errors.New("tokenizers: the file is not a GGUF model, whose first bytes are GGUF")
	}
	var version uint32
	if err := binary.Read(r, binary.LittleEndian, &version); err != nil {
		return nil, err
	}
	g := &GGUF{Version: int(version), Meta: map[string]any{}}
	count := func() (uint64, error) {
		if version == 1 {
			var n uint32
			err := binary.Read(r, binary.LittleEndian, &n)
			return uint64(n), err
		}
		var n uint64
		err := binary.Read(r, binary.LittleEndian, &n)
		return n, err
	}
	readString := func() (string, error) {
		n, err := count()
		if err != nil {
			return "", err
		}
		if n > 1<<30 {
			return "", fmt.Errorf("tokenizers: a GGUF string of %d bytes", n)
		}
		b := make([]byte, n)
		_, err = io.ReadFull(r, b)
		return string(b), err
	}
	var value func(kind uint32) (any, error)
	value = func(kind uint32) (any, error) {
		switch kind {
		case ggufUint8:
			var v uint8
			err := binary.Read(r, binary.LittleEndian, &v)
			return int64(v), err
		case ggufInt8:
			var v int8
			err := binary.Read(r, binary.LittleEndian, &v)
			return int64(v), err
		case ggufUint16:
			var v uint16
			err := binary.Read(r, binary.LittleEndian, &v)
			return int64(v), err
		case ggufInt16:
			var v int16
			err := binary.Read(r, binary.LittleEndian, &v)
			return int64(v), err
		case ggufUint32:
			var v uint32
			err := binary.Read(r, binary.LittleEndian, &v)
			return int64(v), err
		case ggufInt32:
			var v int32
			err := binary.Read(r, binary.LittleEndian, &v)
			return int64(v), err
		case ggufUint64:
			var v uint64
			err := binary.Read(r, binary.LittleEndian, &v)
			return int64(v), err
		case ggufInt64:
			var v int64
			err := binary.Read(r, binary.LittleEndian, &v)
			return v, err
		case ggufFloat32:
			var v float32
			err := binary.Read(r, binary.LittleEndian, &v)
			return float64(v), err
		case ggufFloat64:
			var v float64
			err := binary.Read(r, binary.LittleEndian, &v)
			return v, err
		case ggufBool:
			var v uint8
			err := binary.Read(r, binary.LittleEndian, &v)
			return v != 0, err
		case ggufString:
			return readString()
		case ggufArray:
			var inner uint32
			if err := binary.Read(r, binary.LittleEndian, &inner); err != nil {
				return nil, err
			}
			n, err := count()
			if err != nil {
				return nil, err
			}
			if n > 1<<28 {
				return nil, fmt.Errorf("tokenizers: a GGUF array of %d values", n)
			}
			if inner == ggufUint8 || inner == ggufInt8 {
				b := make([]byte, n)
				_, err := io.ReadFull(r, b)
				return b, err
			}
			out := make([]any, n)
			for i := range out {
				if out[i], err = value(inner); err != nil {
					return nil, err
				}
			}
			return out, nil
		}
		return nil, fmt.Errorf("tokenizers: GGUF value type %d is not one the format defines", kind)
	}
	if _, err := count(); err != nil {
		return nil, err
	}
	pairs, err := count()
	if err != nil {
		return nil, err
	}
	for range pairs {
		key, err := readString()
		if err != nil {
			return nil, err
		}
		var kind uint32
		if err := binary.Read(r, binary.LittleEndian, &kind); err != nil {
			return nil, err
		}
		v, err := value(kind)
		if err != nil {
			return nil, fmt.Errorf("tokenizers: GGUF key %s: %w", key, err)
		}
		g.Meta[key] = v
	}
	return g, nil
}

// A string value
func (g *GGUF) String(key string) string {
	s, _ := g.Meta[key].(string)
	return s
}

// A whole number value
func (g *GGUF) Int(key string) (int, bool) {
	switch v := g.Meta[key].(type) {
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	}
	return 0, false
}

// A boolean value
func (g *GGUF) Bool(key string) (bool, bool) {
	v, ok := g.Meta[key].(bool)
	return v, ok
}

func (g *GGUF) list(key string) []any {
	v, _ := g.Meta[key].([]any)
	return v
}

// Architecture returns the model architecture that the file states under general.architecture.
func (g *GGUF) Architecture() string { return g.String("general.architecture") }

// The context length the model was trained for, 0 when the file says none
func (g *GGUF) ContextLength() int {
	n, _ := g.Int(g.Architecture() + ".context_length")
	return n
}

// The chat template the file carries, empty for none
func (g *GGUF) ChatTemplate() string { return g.String("tokenizer.chat_template") }

// The Hugging Face repositories the model was made from, the source first and its base models after, as org/name
func (g *GGUF) Repos() []string {
	var out []string
	add := func(address string) {
		u, err := url.Parse(address)
		if err != nil || u.Host != "huggingface.co" && !strings.HasSuffix(u.Host, ".huggingface.co") {
			return
		}
		// The owner and the name are words of the hub, never a step up or a folder of their own
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) >= 2 && hubWord(parts[0]) && hubWord(parts[1]) {
			repo := parts[0] + "/" + parts[1]
			for _, have := range out {
				if have == repo {
					return
				}
			}
			out = append(out, repo)
		}
	}
	add(g.String("general.source.repo_url"))
	add(g.String("general.source.url"))
	n, _ := g.Int("general.base_model.count")
	for i := range n {
		add(g.String("general.base_model." + strconv.Itoa(i) + ".repo_url"))
	}
	return out
}

// Whether a part of a repository's address is the owner or the name of one: letters, digits, dots, dashes and underscores, from a letter
// or a digit
func hubWord(part string) bool {
	if part == "" || !isAlnum(part[0]) {
		return false
	}
	for i := range len(part) {
		if c := part[i]; !isAlnum(c) && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func isAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// Token types of a GGUF vocabulary, as SentencePiece numbers its kinds
const (
	ggufNormal      = 1
	ggufUnknown     = 2
	ggufControl     = 3
	ggufUserDefined = 4
	ggufUnused      = 5
	ggufByte        = 6
)

// Tokenizer returns the file's tokenizer, read with llama.cpp's rules for the vocabulary type in tokenizer.ggml.model: an embedded
// tokenizer.json in full, a byte-level BPE vocabulary (gpt2) cut by the split rules for the pre-tokenizer in tokenizer.ggml.pre, a
// SentencePiece BPE vocabulary (llama), a SentencePiece unigram vocabulary (t5) and a WordPiece vocabulary (bert). The type selects the
// algorithm and its text switches. Special token ids, and whether they frame a sequence, come from the file only: a file without them
// frames nothing.
func (g *GGUF) Tokenizer() (*Snapshot, error) {
	template := map[string]string{}
	if t := g.ChatTemplate(); t != "" {
		template["default"] = t
	}
	if embedded := g.String("tokenizer.huggingface.json"); embedded != "" {
		t, err := FromJSON([]byte(embedded))
		if err != nil {
			return nil, err
		}
		for role, key := range ggufRoles {
			if id, ok := g.Int(key); ok {
				if content, ok := t.Token(id); ok {
					t.roles[role] = content
				}
			}
		}
		return &Snapshot{Tokenizer: t, Templates: template}, nil
	}
	kind := g.String("tokenizer.ggml.model")
	tokens := g.list("tokenizer.ggml.tokens")
	if len(tokens) == 0 {
		return nil, fmt.Errorf("tokenizers: the GGUF file has no vocabulary")
	}
	texts := make([]string, len(tokens))
	for i, t := range tokens {
		texts[i], _ = t.(string)
	}
	types := make([]int, len(tokens))
	for i := range types {
		types[i] = ggufNormal
	}
	for i, t := range g.list("tokenizer.ggml.token_type") {
		if v, ok := t.(int64); ok && i < len(types) {
			types[i] = int(v)
		}
	}
	flag := func(key string, fallback bool) bool {
		if v, ok := g.Bool(key); ok {
			return v
		}
		return fallback
	}
	snapshot := &Snapshot{Templates: template, AddBOS: flag("tokenizer.ggml.add_bos_token", false), AddEOS: flag("tokenizer.ggml.add_eos_token", false)}
	var before, after []int
	if id, ok := g.id(texts, "tokenizer.ggml.bos_token_id"); ok && snapshot.AddBOS {
		before = []int{id}
	}
	if id, ok := g.id(texts, "tokenizer.ggml.eos_token_id"); ok && snapshot.AddEOS {
		after = []int{id}
	}
	var err error
	switch kind {
	case "llama":
		snapshot.Tokenizer, err = g.spm(texts, types, before, after, flag("tokenizer.ggml.add_space_prefix", true),
			flag("tokenizer.ggml.remove_extra_whitespaces", false), g.String("tokenizer.ggml.metaspace.prepend_scheme") == "first")
	case "t5":
		snapshot.Tokenizer, err = g.ugm(texts, types, before, after, flag("tokenizer.ggml.add_space_prefix", true),
			flag("tokenizer.ggml.remove_extra_whitespaces", true))
	case "gpt2":
		snapshot.Tokenizer, err = g.bpe(texts, types, before, after)
	case "bert":
		snapshot.Tokenizer, err = g.wpm(texts, types)
	default:
		return nil, fmt.Errorf("tokenizers: the GGUF file's tokenizer has the kind %q, which icebath only reads from the model's own files", kind)
	}
	if err != nil {
		return nil, err
	}
	return snapshot, nil
}

// id returns the token id that the file states under the key, when the vocabulary has that id.
func (g *GGUF) id(texts []string, key string) (int, bool) {
	id, ok := g.Int(key)
	return id, ok && id >= 0 && id < len(texts)
}

// ggufRoles maps each special token role to the key a GGUF file states its id under.
var ggufRoles = map[string]string{"bos": "tokenizer.ggml.bos_token_id", "eos": "tokenizer.ggml.eos_token_id",
	"unk": "tokenizer.ggml.unknown_token_id", "sep": "tokenizer.ggml.seperator_token_id", "pad": "tokenizer.ggml.padding_token_id",
	"cls": "tokenizer.ggml.cls_token_id", "mask": "tokenizer.ggml.mask_token_id"}

// roles returns the special tokens by role, for each role with an id in the file.
func (g *GGUF) roles(texts []string) map[string]string {
	out := map[string]string{}
	for role, key := range ggufRoles {
		if id, ok := g.id(texts, key); ok {
			out[role] = texts[id]
		}
	}
	return out
}

// The special and user defined tokens of a vocabulary, as llama.cpp cuts them out of a text: user defined ones always, control and
// unknown ones when the text's special tokens are read
func ggufSpecials(texts []string, types []int) *matcher {
	m := newMatcher()
	for id, kind := range types {
		switch kind {
		case ggufControl, ggufUnknown:
			m.add(texts[id], AddedToken{ID: id, Content: texts[id], Special: true})
		case ggufUserDefined:
			m.add(texts[id], AddedToken{ID: id, Content: texts[id]})
		}
	}
	return m
}

// A SentencePiece BPE vocabulary: BPE over pieces and scores, a space put before the text and, unless the scheme says first, after every
// special token. This is what llama.cpp's SPM tokenizer does
func (g *GGUF) spm(texts []string, types []int, before, after []int, prefix, removeSpaces, first bool) (Tokenizer, error) {
	scores := g.list("tokenizer.ggml.scores")
	pieces := make([]sentencepiece.Piece, len(texts))
	fallback := false
	for i, text := range texts {
		score := 0.0
		if i < len(scores) {
			score, _ = scores[i].(float64)
		}
		kind := sentencepiece.Kind(types[i])
		if kind < sentencepiece.Normal || kind > sentencepiece.Byte {
			kind = sentencepiece.Normal
		}
		fallback = fallback || kind == sentencepiece.Byte
		pieces[i] = sentencepiece.Piece{Text: text, Score: float32(score), Kind: kind}
	}
	spec := sentencepiece.DefaultSpec()
	spec.Type, spec.ByteFallback, spec.AddDummyPrefix, spec.RemoveExtraWhitespaces = sentencepiece.BPE, fallback, false, removeSpaces
	p, err := sentencepiece.FromPieces(pieces, spec)
	if err != nil {
		return nil, err
	}
	return &ggufPieces{model: p, special: ggufSpecials(texts, types), prefix: prefix, first: first, texts: texts, types: types, before: before,
		after: after, roles: g.roles(texts)}, nil
}

// A SentencePiece unigram vocabulary with the precompiled map the file carries
func (g *GGUF) ugm(texts []string, types []int, before, after []int, prefix, removeSpaces bool) (Tokenizer, error) {
	scores := g.list("tokenizer.ggml.scores")
	pieces := make([]sentencepiece.Piece, len(texts))
	fallback := false
	for i, text := range texts {
		score := 0.0
		if i < len(scores) {
			score, _ = scores[i].(float64)
		}
		kind := sentencepiece.Kind(types[i])
		if kind < sentencepiece.Normal || kind > sentencepiece.Byte {
			kind = sentencepiece.Normal
		}
		fallback = fallback || kind == sentencepiece.Byte
		pieces[i] = sentencepiece.Piece{Text: text, Score: float32(score), Kind: kind}
	}
	spec := sentencepiece.DefaultSpec()
	spec.Type, spec.ByteFallback, spec.AddDummyPrefix, spec.RemoveExtraWhitespaces = sentencepiece.Unigram, fallback, prefix, removeSpaces
	spec.Charsmap, _ = g.Meta["tokenizer.ggml.precompiled_charsmap"].([]byte)
	p, err := sentencepiece.FromPieces(pieces, spec)
	if err != nil {
		return nil, err
	}
	return &ggufPieces{model: p, special: ggufSpecials(texts, types), texts: texts, types: types, whole: true, before: before, after: after,
		roles: g.roles(texts)}, nil
}

// Encodes with a SentencePiece model built from a GGUF vocabulary between the special tokens it cuts out
type ggufPieces struct {
	model         *sentencepiece.Processor
	special       *matcher
	before, after []int
	// A space put before the text, and after special tokens unless first is set. Whole leaves it to the model's own normalizer
	prefix, first, whole bool
	texts                []string
	types                []int
	roles                map[string]string
}

func (t *ggufPieces) Encode(s string, opts Options) (*Encoding, error) {
	s = strings.ToValidUTF8(s, "�")
	out := &Encoding{}
	add := func(id int, at [2]int, special bool) {
		out.IDs, out.Offsets, out.Special = append(out.IDs, id), append(out.Offsets, at), append(out.Special, special)
	}
	if opts.Frame {
		for _, id := range t.before {
			add(id, [2]int{0, 0}, true)
		}
	}
	space := t.prefix
	for _, p := range t.special.cut(newText(s), !opts.Specials) {
		at := p.spanOf(0, len(p.s))
		if p.fixed {
			add(p.id, [2]int{at.a, at.b}, p.special)
			space = t.prefix && !t.first
			continue
		}
		chunk, shift := p.s, 0
		if !t.whole && space && (!t.first || !strings.HasPrefix(chunk, " ")) {
			chunk, shift = " "+chunk, 1
		}
		space = false
		spans, err := t.model.Encode(chunk)
		if err != nil {
			return nil, err
		}
		for _, sp := range spans {
			a, b := max(sp.Start-shift, 0), max(sp.End-shift, 0)
			add(sp.ID, [2]int{at.a + a, at.a + b}, false)
		}
	}
	if opts.Frame {
		for _, id := range t.after {
			add(id, [2]int{len(s), len(s)}, true)
		}
	}
	out.TypeIDs = make([]int, len(out.IDs))
	return out, nil
}

func (t *ggufPieces) Count(s string, opts Options) (int, error) {
	e, err := t.Encode(s, opts)
	if err != nil {
		return 0, err
	}
	return e.Len(), nil
}

func (t *ggufPieces) Decode(ids []int, skip bool) (string, error) {
	var kept []int
	for _, id := range ids {
		if id >= 0 && id < len(t.types) && (t.types[id] == ggufControl || t.types[id] == ggufUnknown) && skip {
			continue
		}
		kept = append(kept, id)
	}
	text := t.model.Decode(kept)
	if t.prefix && !t.whole {
		text = strings.TrimPrefix(text, " ")
	}
	return text, nil
}

func (t *ggufPieces) ID(token string) (int, bool) { return t.model.PieceID(token) }

func (t *ggufPieces) Token(id int) (string, bool) {
	if id < 0 || id >= len(t.texts) {
		return "", false
	}
	return t.texts[id], true
}

func (t *ggufPieces) Size() int { return len(t.texts) }

func (t *ggufPieces) Roles() map[string]string { return t.roles }

// A byte-level BPE vocabulary with the file's merges, cut first by the split rules for the file's stated pre-tokenizer
func (g *GGUF) bpe(texts []string, types []int, before, after []int) (Tokenizer, error) {
	stated := g.String("tokenizer.ggml.pre")
	if stated == "" {
		stated = "default"
	}
	pre, ok := ggufPre[stated]
	if !ok {
		return nil, fmt.Errorf("tokenizers: the GGUF file's pre-tokenizer %q is one icebath reads only from the model's own files", stated)
	}
	vocab := make(map[string]int, len(texts))
	for i, text := range texts {
		vocab[text] = i
	}
	var merges [][2]string
	for _, m := range g.list("tokenizer.ggml.merges") {
		line, _ := m.(string)
		left, right, ok := strings.Cut(line, " ")
		if !ok {
			return nil, fmt.Errorf("tokenizers: the GGUF merge %q is not two tokens", line)
		}
		merges = append(merges, [2]string{left, right})
	}
	splits := make([]part, 0, len(pre.splits))
	for _, expr := range pre.splits {
		splits = append(splits, part{"type": "Split", "pattern": part{"Regex": expr}, "behavior": "Isolated", "invert": false})
	}
	doc := part{
		"version":       "2.0",
		"pre_tokenizer": part{"type": "Sequence", "pretokenizers": splits},
		"model":         part{"type": "BPE", "vocab": vocab, "merges": merges, "byte_level": true, "ignore_merges": pre.ignoreMerges},
		"decoder":       part{"type": "ByteLevel"},
	}
	var added []AddedToken
	for id, kind := range types {
		switch kind {
		case ggufControl, ggufUnknown:
			added = append(added, AddedToken{ID: id, Content: texts[id], Special: true})
		case ggufUserDefined:
			added = append(added, AddedToken{ID: id, Content: texts[id]})
		}
	}
	doc["added_tokens"] = added
	data, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	t, err := FromJSON(data)
	if err != nil {
		return nil, err
	}
	t.post = &postProcessor{single: []templatePiece{{seq: -1, ids: before}, {seq: 0}, {seq: -1, ids: after}}, pair: defaultPair}
	t.roles = g.roles(texts)
	return t, nil
}

// A WordPiece vocabulary: llama.cpp stores word starts with ▁ before them and continuations bare, which become WordPiece's bare starts and
// ## continuations again. The unknown token is the file's stated unknown token, otherwise the first token with the unknown type. The
// classification and separator tokens frame a sequence when the file states both.
func (g *GGUF) wpm(texts []string, types []int) (Tokenizer, error) {
	vocab := make(map[string]int, len(texts))
	for i, text := range texts {
		switch {
		case types[i] == ggufControl || types[i] == ggufUnknown || types[i] == ggufUserDefined:
			vocab[text] = i
		case strings.HasPrefix(text, "▁"):
			vocab[strings.TrimPrefix(text, "▁")] = i
		default:
			vocab["##"+text] = i
		}
	}
	lower := true
	if v, ok := g.Bool("tokenizer.ggml.normalizer.lowercase"); ok {
		lower = v
	}
	unkToken := ""
	if unk, ok := g.id(texts, "tokenizer.ggml.unknown_token_id"); ok {
		unkToken = texts[unk]
	} else if unk := slices.Index(types, ggufUnknown); unk >= 0 {
		unkToken = texts[unk]
	}
	doc := part{
		"normalizer":    part{"type": "BertNormalizer", "clean_text": true, "handle_chinese_chars": true, "strip_accents": nil, "lowercase": lower},
		"pre_tokenizer": part{"type": "BertPreTokenizer"},
		"model":         part{"type": "WordPiece", "vocab": vocab, "unk_token": unkToken, "continuing_subword_prefix": "##", "max_input_chars_per_word": 100},
		"decoder":       part{"type": "WordPiece", "prefix": "##", "cleanup": true},
	}
	data, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	t, err := FromJSON(data)
	if err != nil {
		return nil, err
	}
	var added []AddedToken
	for id, kind := range types {
		if kind == ggufControl || kind == ggufUnknown {
			added = append(added, AddedToken{ID: id, Content: texts[id], Special: true})
		}
	}
	if err := t.added.add(added, t.normalizer); err != nil {
		return nil, err
	}
	t.roles = g.roles(texts)
	cls, clsStated := g.id(texts, "tokenizer.ggml.cls_token_id")
	if !clsStated {
		cls, clsStated = g.id(texts, "tokenizer.ggml.bos_token_id")
	}
	sep, sepStated := g.id(texts, "tokenizer.ggml.seperator_token_id")
	if clsStated && sepStated {
		t.post = &postProcessor{single: []templatePiece{{seq: -1, ids: []int{cls}}, {seq: 0}, {seq: -1, ids: []int{sep}}},
			pair: []templatePiece{{seq: -1, ids: []int{cls}}, {seq: 0}, {seq: -1, ids: []int{sep}}, {seq: 1, typeID: 1}, {seq: -1, ids: []int{sep}, typeID: 1}}}
	}
	return t, nil
}
