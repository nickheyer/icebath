// Package tiktoken implements OpenAI's byte-pair encoding tokenizer with regex pre-tokenization, ranked merge tables, and special tokens.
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

// Encoding tokenizes and detokenizes text using a split pattern, ranked byte pairs, and special tokens.
type Encoding struct {
	Name     string
	ranks    map[string]int
	tokens   map[int]string
	pattern  *regexp2.Regexp
	specials map[string]int
	special  *regexp.Regexp
	size     int
}

// New constructs an Encoding from a tiktoken split pattern, byte-string ranks, and special-token IDs.
func New(name, split string, ranks map[string]int, specials map[string]int) (*Encoding, error) {
	re, err := pattern.Compile(split, pattern.Fancy)
	if err != nil {
		return nil, fmt.Errorf("tiktoken: %s split pattern: %w", name, err)
	}
	e := &Encoding{Name: name, ranks: ranks, tokens: make(map[int]string, len(ranks)+len(specials)), pattern: re, specials: specials}
	for token, rank := range ranks {
		e.tokens[rank] = token
		e.size = max(e.size, rank+1)
	}
	names := make([]string, 0, len(specials))
	// Multiple special tokens may share an ID (e.g., <|endofprompt|> and <|reserved_200018|> in o200k_harmony); sort keys so Decode picks the last one deterministically.
	for _, token := range slices.Sorted(maps.Keys(specials)) {
		id := specials[token]
		if _, ranked := ranks[e.tokens[id]]; ranked && e.tokens[id] != "" {
			return nil, fmt.Errorf("tiktoken: %s special token %q collides with ranked token ID %d", name, token, id)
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

// Encode returns the token IDs for text, treating special tokens literally unless specials is true.
func (e *Encoding) Encode(text string, specials bool) []int {
	ids, _ := e.encode(text, specials, false)
	return ids
}

// Spans returns the token IDs for text along with the input byte range [start, end) covered by each token.
func (e *Encoding) Spans(text string, specials bool) ([]int, [][2]int) {
	return e.encode(text, specials, true)
}

// Count returns the number of tokens in text.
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

// ordinary encodes text[from:to] without special-token matching and appends the results.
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

// EncodeOrdinary returns the token IDs for text with special tokens treated as ordinary text.
func (e *Encoding) EncodeOrdinary(text string) []int {
	return e.Encode(text, false)
}

// DecodeBytes concatenates the raw byte sequences for ids.
func (e *Encoding) DecodeBytes(ids []int) []byte {
	var out []byte
	for _, id := range ids {
		out = append(out, e.tokens[id]...)
	}
	return out
}

// Decode converts ids to valid UTF-8 text, replacing invalid byte sequences with U+FFFD.
func (e *Encoding) Decode(ids []int) string {
	return strings.ToValidUTF8(string(e.DecodeBytes(ids)), "�")
}

// Token returns the byte string for a token ID, including special tokens.
func (e *Encoding) Token(id int) (string, bool) {
	token, ok := e.tokens[id]
	return token, ok
}

// ID returns the token ID for a byte string, including special tokens.
func (e *Encoding) ID(token string) (int, bool) {
	if id, ok := e.specials[token]; ok {
		return id, true
	}
	id, ok := e.ranks[token]
	return id, ok
}

// Special reports whether id is a special token.
func (e *Encoding) Special(id int) bool {
	token, ok := e.tokens[id]
	if !ok {
		return false
	}
	special, ok := e.specials[token]
	return ok && special == id
}

// Size returns one past the highest token ID in the encoding.
func (e *Encoding) Size() int {
	return e.size
}

// Specials returns the map of special tokens to their IDs.
func (e *Encoding) Specials() map[string]int {
	return e.specials
}

func rankOf(ranks map[string]int, piece string) int {
	if rank, ok := ranks[piece]; ok {
		return rank
	}
	return maxRank
}

// bytePairSplit splits a piece into token byte ranges using a linear merge under 100 bytes and a heap merge above.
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

// bytePairMerge iteratively merges the lowest-ranked adjacent pair (leftmost on ties) until no merges remain.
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

// bytePairMergeLarge performs heap-based BPE merging on long pieces and returns token byte ranges.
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
