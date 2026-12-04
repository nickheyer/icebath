package tokenizers

import (
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A token cut out of the text before the model runs, as tokenizer.json's added_tokens and a config's added_tokens_decoder write them
type AddedToken struct {
	ID         int    `json:"id"`
	Content    string `json:"content"`
	SingleWord bool   `json:"single_word"`
	LStrip     bool   `json:"lstrip"`
	RStrip     bool   `json:"rstrip"`
	Normalized bool   `json:"normalized"`
	Special    bool   `json:"special"`
	// A control token of tokenizer.json 2.0
	Control bool `json:"control"`
}

// Reads an added token, one that does not say whether it is normalized being so unless it is special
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

// Finds added tokens in a text: the one that starts earliest, the longest of those
type matcher struct {
	edges  map[uint32]int32
	ends   []int32
	tokens []AddedToken
	first  [256]bool
}

func newMatcher() *matcher { return &matcher{edges: map[uint32]int32{}, ends: []int32{-1}} }

// Adds a token under the text it is matched by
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

// The longest token that starts at byte i and where it ends
func (m *matcher) at(s string, i int) (*AddedToken, int) {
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
			found, end = &m.tokens[idx], j+1
		}
	}
	return found, end
}

// The first token at or past byte from, the longest of those starting there
func (m *matcher) next(s string, from int) (*AddedToken, int, int) {
	for i := from; i < len(s); i++ {
		if token, end := m.at(s, i); token != nil {
			return token, i, end
		}
	}
	return nil, 0, 0
}

// Whitespace as added tokens strip it: ASCII space, tab to carriage return, and Unicode's
func addedSpace(r rune) bool {
	if r < 0x80 {
		return r == ' ' || r >= 0x09 && r <= 0x0D
	}
	return unicode.IsSpace(r)
}

// Whether the match stands alone: no word character just before or just after it
func singleWord(s string, start, end int) bool {
	before, _ := utf8.DecodeLastRuneInString(s[:start])
	after, _ := utf8.DecodeRuneInString(s[end:])
	return (start == 0 || !isWord(before)) && (end == len(s) || !isWord(after))
}

// The text as pieces, each added token fixed with its id and the stretches between them left open. Special tokens are left as text
// when skipSpecial is set
func (m *matcher) cut(t text, skipSpecial bool) []piece {
	s := t.s
	var out []piece
	last, search := 0, 0
	for search < len(s) {
		token, start, end := m.next(s, search)
		if token == nil {
			break
		}
		if skipSpecial && token.Special {
			search = end
			continue
		}
		if token.SingleWord && !singleWord(s, start, end) {
			search = start + 1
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

// The added vocabulary of a tokenizer: tokens by id and content, matched raw or after normalization
type added struct {
	tokens    []AddedToken
	byID      map[int]int
	byContent map[string]int
	// What each token is matched by: its content, or for a normalized token its content normalized
	shown  []string
	raw    *matcher
	cooked *matcher
}

func newAdded() *added {
	return &added{byID: map[int]int{}, byContent: map[string]int{}, raw: newMatcher(), cooked: newMatcher()}
}

// Adds tokens, one already there keeping its place with the new settings, and builds the matchers again: the normalized form of a token is
// what the normalizer makes of it as text past the start of a sequence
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

// The token of an id
func (a *added) token(id int) (AddedToken, bool) {
	i, ok := a.byID[id]
	if !ok {
		return AddedToken{}, false
	}
	return a.tokens[i], true
}

// The id of a token by its content
func (a *added) id(content string) (int, bool) {
	i, ok := a.byContent[content]
	if !ok {
		return 0, false
	}
	return a.tokens[i].ID, true
}

// A text standing at byte offset of a sequence, for what a normalizer that reads the offset makes of it
func newTextAt(s string, offset int) text {
	t := newText(s)
	for i := range t.align {
		t.align[i].a += offset
		t.align[i].b += offset
	}
	return t
}
