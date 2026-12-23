package tokenizers

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/tokenizers/tiktoken"
)

// tekken implements a tekken.json tokenizer where IDs below shift are special tokens and remaining IDs are shifted vocab ranks.
type tekken struct {
	enc      *tiktoken.Encoding
	shift    int
	specials []string
	byText   map[string]int
	matcher  *matcher
	before   []int
	after    []int
	role     map[string]string
}

// Tekken parses a tekken.json file into a Tokenizer without automatic BOS/EOS framing.
// Omitted special_tokens entries use numbered placeholder names.
func Tekken(data []byte) (Tokenizer, error) {
	var doc struct {
		Config struct {
			Pattern                 string `json:"pattern"`
			Version                 string `json:"version"`
			DefaultVocabSize        int    `json:"default_vocab_size"`
			DefaultNumSpecialTokens int    `json:"default_num_special_tokens"`
		} `json:"config"`
		Vocab []struct {
			Rank       int    `json:"rank"`
			TokenBytes string `json:"token_bytes"`
		} `json:"vocab"`
		SpecialTokens []struct {
			Rank     int    `json:"rank"`
			TokenStr string `json:"token_str"`
		} `json:"special_tokens"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("tokenizers: tekken.json: %w", err)
	}
	special := doc.Config.DefaultNumSpecialTokens
	size := doc.Config.DefaultVocabSize
	if special < 0 || special > 1<<20 || size < special {
		return nil, fmt.Errorf("tokenizers: tekken.json has invalid vocab/special counts (%d, %d)", size, special)
	}
	if size > len(doc.Vocab)+special {
		return nil, fmt.Errorf("tokenizers: tekken.json declares %d IDs, exceeding %d vocab tokens plus %d special tokens", size, len(doc.Vocab), special)
	}
	var names []string
	if doc.SpecialTokens != nil {
		names = make([]string, len(doc.SpecialTokens))
		for i, s := range doc.SpecialTokens {
			if s.Rank != i {
				return nil, fmt.Errorf("tokenizers: tekken.json special token %q at index %d has rank %d", s.TokenStr, i, s.Rank)
			}
			names[i] = s.TokenStr
		}
	}
	if len(names) > special {
		return nil, fmt.Errorf("tokenizers: tekken.json defines %d special tokens, exceeding limit %d", len(names), special)
	}
	t := &tekken{shift: special, byText: map[string]int{}, matcher: newMatcher(), role: map[string]string{}}
	for i := range special {
		name := fmt.Sprintf("<SPECIAL_%d>", i)
		if i < len(names) {
			name = names[i]
		}
		t.specials = append(t.specials, name)
		t.byText[name] = i
		t.matcher.add(name, AddedToken{ID: i, Content: name, Special: true})
	}
	inner := size - special
	ranks := make(map[string]int, inner)
	for i, entry := range doc.Vocab[:inner] {
		if entry.Rank != i {
			return nil, fmt.Errorf("tokenizers: tekken.json vocab token at index %d has rank %d", i, entry.Rank)
		}
		token, err := base64.StdEncoding.DecodeString(entry.TokenBytes)
		if err != nil {
			return nil, fmt.Errorf("tokenizers: tekken.json token %d: %w", i, err)
		}
		ranks[string(token)] = i
	}
	enc, err := tiktoken.New("tekken", doc.Config.Pattern, ranks, nil)
	if err != nil {
		return nil, err
	}
	t.enc = enc
	return t, nil
}

func loadTekken(src Source, cfg *settings) (Tokenizer, error) {
	data, err := src.Read("tekken.json")
	if err != nil {
		return nil, err
	}
	t, err := Tekken(data)
	if err != nil {
		return nil, err
	}
	k := t.(*tekken)
	k.role = cfg.roles()
	k.before, k.after, err = cfg.frame(k.ID)
	return k, err
}

func (t *tekken) Encode(s string, opts Options) (*Encoding, error) {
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
	pieces := []piece{{text: newText(s)}}
	if opts.Specials {
		pieces = t.matcher.cut(newText(s), false)
	}
	for _, p := range pieces {
		at := p.spanOf(0, len(p.s))
		if p.fixed {
			add(p.id, [2]int{at.a, at.b}, true)
			continue
		}
		ids, spans := t.enc.Spans(p.s, false)
		for i, id := range ids {
			add(id+t.shift, [2]int{at.a + spans[i][0], at.a + spans[i][1]}, false)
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

func (t *tekken) Count(s string, opts Options) (int, error) {
	e, err := t.Encode(s, opts)
	if err != nil {
		return 0, err
	}
	return e.Len(), nil
}

func (t *tekken) Decode(ids []int, skip bool) (string, error) {
	var out strings.Builder
	var run []int
	flush := func() {
		out.WriteString(t.enc.Decode(run))
		run = run[:0]
	}
	for _, id := range ids {
		if id < t.shift {
			flush()
			if !skip && id >= 0 {
				out.WriteString(t.specials[id])
			}
			continue
		}
		run = append(run, id-t.shift)
	}
	flush()
	return out.String(), nil
}

func (t *tekken) ID(token string) (int, bool) {
	if id, ok := t.byText[token]; ok {
		return id, true
	}
	id, ok := t.enc.ID(token)
	return id + t.shift, ok
}

func (t *tekken) Token(id int) (string, bool) {
	if id >= 0 && id < t.shift {
		return t.specials[id], true
	}
	return t.enc.Token(id - t.shift)
}

func (t *tekken) Size() int { return t.enc.Size() + t.shift }

func (t *tekken) Roles() map[string]string { return t.role }
