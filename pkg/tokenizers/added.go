package tokenizers

import (
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"
)

// AddedToken represents a token matched before model tokenization, as in added_tokens or added_tokens_decoder.
type AddedToken struct {
	ID         int    `json:"id"`
	Content    string `json:"content"`
	SingleWord bool   `json:"single_word"`
	LStrip     bool   `json:"lstrip"`
	RStrip     bool   `json:"rstrip"`
	Normalized bool   `json:"normalized"`
	Special    bool   `json:"special"`
	// Control marks a tokenizer.json 2.0 control token.
	Control bool `json:"control"`
}

// UnmarshalJSON decodes an AddedToken, defaulting Normalized to !Special when omitted.
func (a *AddedToken) UnmarshalJSON(data []byte) error {
	var spelled struct {
		ID         int    `json:"id"`
		Content    string `json:"content"`
		SingleWord bool   `json:"single_word"`
		LStrip     bool   `json:"lstrip"`
		RStrip     bool   `json:"rstrip"`
		Normalized *bool  `json:"normalized"`
		Special    bool   `json:"special"`
		Control    bool   `json:"control"`
	}
	if err := json.Unmarshal(data, &spelled); err != nil {
		return err
	}
	*a = AddedToken{ID: spelled.ID, Content: spelled.Content, SingleWord: spelled.SingleWord, LStrip: spelled.LStrip, RStrip: spelled.RStrip,
		Normalized: !spelled.Special, Special: spelled.Special, Control: spelled.Control}
	if spelled.Normalized != nil {
		a.Normalized = *spelled.Normalized
	}
	return nil
}

// matcher finds added tokens in text using earliest-start, longest-match semantics.
type matcher struct {
	edges  map[uint32]int32
	ends   []int32
	tokens []AddedToken
	first  [256]bool
}

func newMatcher() *matcher { return &matcher{edges: map[uint32]int32{}, ends: []int32{-1}} }

// add inserts a token indexed by content.
func (m *matcher) add(content string, token AddedToken) {
	if content == "" {
		return
	}
	m.first[content[0]] = true
	node := int32(0)
	for i := 0; i < len(content); i++ {
		key := uint32(node)<<8 | uint32(content[i])
		next, ok := m.edges[key]
		if !ok {
			next = int32(len(m.ends))
			m.ends = append(m.ends, -1)
			m.edges[key] = next
		}
		node = next
	}
	if m.ends[node] < 0 {
		m.ends[node] = int32(len(m.tokens))
		m.tokens = append(m.tokens, token)
	} else {
		m.tokens[m.ends[node]] = token
	}
}

// at returns the longest token starting at byte i and its end offset.
func (m *matcher) at(s string, i int) (*AddedToken, int) {
	return m.atWhere(s, i, nil)
}

// atWhere returns the longest token starting at byte i that satisfies accept (when non-nil) and its end offset.
func (m *matcher) atWhere(s string, i int, accept func(*AddedToken, int, int) bool) (*AddedToken, int) {
	if !m.first[s[i]] {
		return nil, 0
	}
	var found *AddedToken
	end := 0
	node := int32(0)
	for j := i; j < len(s); j++ {
		next, ok := m.edges[uint32(node)<<8|uint32(s[j])]
		if !ok {
			break
		}
		node = next
		if idx := m.ends[node]; idx >= 0 {
			candidate := &m.tokens[idx]
			if accept == nil || accept(candidate, i, j+1) {
				found, end = candidate, j+1
			}
		}
	}
	return found, end
}

// next returns the first token at or after byte from, choosing the longest match there.
func (m *matcher) next(s string, from int) (*AddedToken, int, int) {
	return m.nextWhere(s, from, nil)
}

// nextWhere returns the first token at or after byte from that satisfies accept (when non-nil), choosing the longest match there.
func (m *matcher) nextWhere(s string, from int, accept func(*AddedToken, int, int) bool) (*AddedToken, int, int) {
	for i := from; i < len(s); i++ {
		if token, end := m.atWhere(s, i, accept); token != nil {
			return token, i, end
		}
	}
	return nil, 0, 0
}

// addedSpace reports whether r is stripped as whitespace by added-token lstrip/rstrip rules.
func addedSpace(r rune) bool {
	if r < 0x80 {
		return r == ' ' || r >= 0x09 && r <= 0x0D
	}
	return unicode.IsSpace(r)
}

// singleWord reports whether the span [start:end] is bounded by non-word characters.
func singleWord(s string, start, end int) bool {
	before, _ := utf8.DecodeLastRuneInString(s[:start])
	after, _ := utf8.DecodeRuneInString(s[end:])
	return (start == 0 || !isWord(before)) && (end == len(s) || !isWord(after))
}

// cut splits t into fixed added-token pieces and remaining text pieces, skipping special tokens when skipSpecial is true.
func (m *matcher) cut(t text, skipSpecial bool) []piece {
	s := t.s
	accept := func(token *AddedToken, start, end int) bool {
		return !token.SingleWord || singleWord(s, start, end)
	}
	var out []piece
	last, search := 0, 0
	for search < len(s) {
		token, start, end := m.nextWhere(s, search, accept)
		if token == nil {
			break
		}
		if skipSpecial && token.Special {
			search = end
			continue
		}
		if token.LStrip {
			start = max(len(strings.TrimRightFunc(s[:start], addedSpace)), last)
		}
		if token.RStrip {
			end = len(s) - len(strings.TrimLeftFunc(s[end:], addedSpace))
		}
		if last < start {
			out = append(out, piece{text: t.slice(last, start)})
		}
		out = append(out, piece{text: t.slice(start, end), id: token.ID, fixed: true, special: token.Special})
		last, search = end, end
	}
	if last < len(s) {
		out = append(out, piece{text: t.slice(last, len(s))})
	}
	return out
}

// added stores a tokenizer's added vocabulary with raw and normalized matchers.
type added struct {
	tokens    []AddedToken
	byID      map[int]int
	byContent map[string]int
	// shown stores each token's matching text (raw or normalized).
	shown  []string
	raw    *matcher
	cooked *matcher
}

func newAdded() *added {
	return &added{byID: map[int]int{}, byContent: map[string]int{}, raw: newMatcher(), cooked: newMatcher()}
}

// add registers or updates tokens and rebuilds the raw and normalized matchers.
// Normalized tokens are normalized at a non-zero offset so start-of-sequence rules do not apply.
func (a *added) add(tokens []AddedToken, normalize normalizer) error {
	for _, token := range tokens {
		if token.Content == "" {
			continue
		}
		if i, ok := a.byContent[token.Content]; ok {
			delete(a.byID, a.tokens[i].ID)
			a.tokens[i] = token
			a.byID[token.ID] = i
			continue
		}
		a.byContent[token.Content] = len(a.tokens)
		a.byID[token.ID] = len(a.tokens)
		a.tokens = append(a.tokens, token)
	}
	a.raw, a.cooked = newMatcher(), newMatcher()
	a.shown = make([]string, len(a.tokens))
	for i, token := range a.tokens {
		a.shown[i] = token.Content
		if !token.Normalized {
			a.raw.add(token.Content, token)
			continue
		}
		content := newTextAt(token.Content, 1)
		if normalize != nil {
			var err error
			if content, err = normalize(content); err != nil {
				return err
			}
		}
		a.shown[i] = content.s
		a.cooked.add(content.s, token)
	}
	return nil
}

// token returns the AddedToken for id.
func (a *added) token(id int) (AddedToken, bool) {
	i, ok := a.byID[id]
	if !ok {
		return AddedToken{}, false
	}
	return a.tokens[i], true
}

// id returns the ID for a token's content.
func (a *added) id(content string) (int, bool) {
	i, ok := a.byContent[content]
	if !ok {
		return 0, false
	}
	return a.tokens[i].ID, true
}

// newTextAt creates a text value shifted by byte offset for offset-sensitive normalizers.
func newTextAt(s string, offset int) text {
	t := newText(s)
	for i := range t.align {
		t.align[i].a += offset
		t.align[i].b += offset
	}
	return t
}
