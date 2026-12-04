// Package tiktoken is the byte-pair encoding OpenAI's models count tokens with: a vocabulary of byte strings ranked by merge priority, a
// pattern that cuts text into pieces before the merges, and special tokens, read from the rank files OpenAI publishes
package tiktoken

import (
	"container/heap"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/pkg/tokenizers/pattern"
)

const maxRank = math.MaxInt

// A vocabulary of ranked byte strings with the pattern that cuts text before merging and the special tokens beside it
type Encoding struct {
	Name     string
	ranks    map[string]int
	tokens   map[int]string
	pattern  *regexp2.Regexp
	specials map[string]int
	special  *regexp.Regexp
	size     int
}

// Encoding of a split pattern in tiktoken's own syntax, the ranks of its byte strings and its special tokens by id
func New(name, split string, ranks map[string]int, specials map[string]int) (*Encoding, error) {
	re, err := pattern.Compile(split, pattern.Fancy)
	if err != nil {
		return nil, fmt.Errorf("tiktoken: the split pattern of %s: %w", name, err)
	}
	e := &Encoding{Name: name, ranks: ranks, tokens: make(map[int]string, len(ranks)+len(specials)), pattern: re, specials: specials}
	for token, rank := range ranks {
		e.tokens[rank] = token
		e.size = max(e.size, rank+1)
	}
	names := make([]string, 0, len(specials))
	// Two special tokens may share an id, as o200k_harmony's <|endofprompt|> and <|reserved_200018|> do: the id decodes as the one that
	// sorts last, the same every time
	for _, token := range slices.Sorted(maps.Keys(specials)) {
		id := specials[token]
		if _, ranked := ranks[e.tokens[id]]; ranked && e.tokens[id] != "" {
			return nil, fmt.Errorf("tiktoken: %s gives the special token %q the id %d of a ranked token", name, token, id)
		}
		e.tokens[id] = token
		e.size = max(e.size, id+1)
		names = append(names, regexp.QuoteMeta(token))
	}
	if len(names) > 0 {
		slices.SortFunc(names, func(a, b string) int {
			if len(a) != len(b) {
				return len(b) - len(a)
			}
			return strings.Compare(a, b)
		})
		e.special = regexp.MustCompile(strings.Join(names, "|"))
	}
	return e, nil
}

// Tokens of a text, a special token written in it read as itself when specials is set and as text otherwise
func (e *Encoding) Encode(text string, specials bool) []int {
	ids, _ := e.encode(text, specials, false)
	return ids
}

// Tokens of a text with the byte range of the text each covers. A token of part of a character covers the bytes it holds
func (e *Encoding) Spans(text string, specials bool) ([]int, [][2]int) {
	return e.encode(text, specials, true)
}

// Number of tokens of a text
func (e *Encoding) Count(text string, specials bool) int {
	ids, _ := e.encode(text, specials, false)
	return len(ids)
}

func (e *Encoding) encode(text string, specials, spans bool) ([]int, [][2]int) {
	text = strings.ToValidUTF8(text, "�")
	var ids []int
	var where [][2]int
	at := 0
	for at < len(text) {
		end := len(text)
		var found []int
		if specials && e.special != nil {
			if found = e.special.FindStringIndex(text[at:]); found != nil {
				end = at + found[0]
			}
		}
		ids, where = e.ordinary(text, at, end, ids, where, spans)
		if found == nil {
			break
		}
		ids = append(ids, e.specials[text[at+found[0]:at+found[1]]])
		if spans {
			where = append(where, [2]int{at + found[0], at + found[1]})
		}
		at += found[1]
	}
	return ids, where
}

// Tokens of text[from:to] with no special token read, appended
func (e *Encoding) ordinary(text string, from, to int, ids []int, where [][2]int, spans bool) ([]int, [][2]int) {
	if from >= to {
		return ids, where
	}
	pieces, err := pattern.Find(e.pattern, text[from:to])
	if err != nil {
		pieces = [][2]int{{0, to - from}}
	}
	for _, p := range pieces {
		a, b := from+p[0], from+p[1]
		piece := text[a:b]
		if rank, ok := e.ranks[piece]; ok {
			ids = append(ids, rank)
			if spans {
				where = append(where, [2]int{a, b})
			}
			continue
		}
		for _, part := range bytePairSplit(piece, e.ranks) {
			ids = append(ids, e.ranks[piece[part[0]:part[1]]])
			if spans {
				where = append(where, [2]int{a + part[0], a + part[1]})
			}
		}
	}
	return ids, where
}

// Tokens of a text with every special token read as text
func (e *Encoding) EncodeOrdinary(text string) []int {
	return e.Encode(text, false)
}

// Bytes of the tokens, joined
func (e *Encoding) DecodeBytes(ids []int) []byte {
	var out []byte
	for _, id := range ids {
		out = append(out, e.tokens[id]...)
	}
	return out
}

// Text of the tokens, bytes that are no text replaced as tiktoken replaces them
func (e *Encoding) Decode(ids []int) string {
	return strings.ToValidUTF8(string(e.DecodeBytes(ids)), "�")
}

// Byte string of a token, special tokens among them
func (e *Encoding) Token(id int) (string, bool) {
	token, ok := e.tokens[id]
	return token, ok
}

// Id of a byte string as one token, special tokens among them
func (e *Encoding) ID(token string) (int, bool) {
	if id, ok := e.specials[token]; ok {
		return id, true
	}
	id, ok := e.ranks[token]
	return id, ok
}

// Whether the id is a special token's
func (e *Encoding) Special(id int) bool {
	token, ok := e.tokens[id]
	if !ok {
		return false
	}
	special, ok := e.specials[token]
	return ok && special == id
}

// Ids the encoding knows, one past the highest
func (e *Encoding) Size() int {
	return e.size
}

// Special tokens by id
func (e *Encoding) Specials() map[string]int {
	return e.specials
}

func rankOf(ranks map[string]int, piece string) int {
	if rank, ok := ranks[piece]; ok {
		return rank
	}
	return maxRank
}

// Byte ranges of the tokens of one piece: the linear merge below a hundred bytes and the heap above it, as tiktoken does
func bytePairSplit(piece string, ranks map[string]int) [][2]int {
	if len(piece) == 1 {
		return [][2]int{{0, 1}}
	}
	if len(piece) < 100 {
		parts := bytePairMerge(ranks, piece)
		out := make([][2]int, 0, len(parts)-1)
		for i := 0; i+1 < len(parts); i++ {
			out = append(out, [2]int{parts[i].start, parts[i+1].start})
		}
		return out
	}
	return bytePairMergeLarge(ranks, piece)
}

type part struct{ start, rank int }

// Merges the lowest ranked adjacent pair, the leftmost first, until none merges
func bytePairMerge(ranks map[string]int, piece string) []part {
	parts := make([]part, 0, len(piece)+1)
	minRank, minIdx := maxRank, -1
	for i := 0; i < len(piece)-1; i++ {
		r := rankOf(ranks, piece[i:i+2])
		if r < minRank {
			minRank, minIdx = r, i
		}
		parts = append(parts, part{i, r})
	}
	parts = append(parts, part{len(piece) - 1, maxRank}, part{len(piece), maxRank})
	rankAt := func(i int) int {
		if i+3 < len(parts) {
			return rankOf(ranks, piece[parts[i].start:parts[i+3].start])
		}
		return maxRank
	}
	for minRank != maxRank {
		i := minIdx
		if i > 0 {
			parts[i-1].rank = rankAt(i - 1)
		}
		parts[i].rank = rankAt(i)
		parts = append(parts[:i+1], parts[i+2:]...)
		minRank, minIdx = maxRank, -1
		for j := 0; j < len(parts)-1; j++ {
			if parts[j].rank < minRank {
				minRank, minIdx = parts[j].rank, j
			}
		}
	}
	return parts
}

type merge struct{ start, rank int }

type mergeHeap []merge

func (h mergeHeap) Len() int { return len(h) }
func (h mergeHeap) Less(i, j int) bool {
	if h[i].rank != h[j].rank {
		return h[i].rank < h[j].rank
	}
	return h[i].start < h[j].start
}
func (h mergeHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *mergeHeap) Push(x any)   { *h = append(*h, x.(merge)) }
func (h *mergeHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

type mergeState struct{ prev, end, nextEnd, nextRank, curRank int }

// The heap merge of a long piece, the lowest rank then the leftmost start first, as byte ranges
func bytePairMergeLarge(ranks map[string]int, piece string) [][2]int {
	state := make([]mergeState, 0, len(piece))
	state = append(state, mergeState{prev: -1, end: 1, nextEnd: 2, nextRank: maxRank, curRank: maxRank})
	h := &mergeHeap{}
	for i := 0; i < len(piece)-1; i++ {
		if r, ok := ranks[piece[i:i+2]]; ok {
			heap.Push(h, merge{i, r})
			state[i].nextRank = r
		}
		state = append(state, mergeState{prev: i, end: i + 2, nextEnd: i + 3, nextRank: maxRank, curRank: maxRank})
	}
	potential := func(start, nextEnd int) {
		state[start].nextEnd = nextEnd
		state[start].nextRank = maxRank
		if nextEnd <= len(piece) {
			if r, ok := ranks[piece[start:nextEnd]]; ok {
				heap.Push(h, merge{start, r})
				state[start].nextRank = r
			}
		}
	}
	for h.Len() > 0 {
		left := heap.Pop(h).(merge)
		if left.rank == maxRank {
			break
		}
		if left.rank != state[left.start].nextRank {
			continue
		}
		leftStart := left.start
		rightStart := state[leftStart].end
		rightEnd := state[leftStart].nextEnd
		rightNextEnd := state[rightStart].nextEnd
		state[leftStart].curRank = state[leftStart].nextRank
		state[leftStart].end = rightEnd
		potential(leftStart, rightNextEnd)
		if rightEnd < len(state) {
			state[rightEnd].prev = leftStart
		}
		if leftStart > 0 {
			potential(state[leftStart].prev, rightEnd)
		}
		state[rightStart].nextRank = maxRank
	}
	var out [][2]int
	for i := 0; i < len(state); i = state[i].end {
		out = append(out, [2]int{i, state[i].end})
	}
	return out
}
