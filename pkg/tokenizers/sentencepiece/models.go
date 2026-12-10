package sentencepiece

import (
	"container/heap"
	"math"
)

// segmenter segments normalized text into encoded pieces.
type segmenter interface {
	encode(normalized string) []encoded
}

const unkPenalty = float32(10.0)

type trieNode struct {
	next map[byte]*trieNode
	id   int
}

// unigramModel segments text using the highest-scoring Viterbi path.
type unigramModel struct {
	*pieceTable
	root     *trieNode
	minScore float32
}

// newUnigramModel builds the piece trie and records the minimum normal piece score.
func newUnigramModel(pieces []Piece, spec Spec) (*unigramModel, error) {
	table, err := newPieceTable(pieces, spec, true)
	if err != nil {
		return nil, err
	}
	m := &unigramModel{pieceTable: table, root: &trieNode{id: -1}, minScore: math.MaxFloat32}
	for _, p := range pieces {
		if math.IsNaN(float64(p.Score)) || math.IsInf(float64(p.Score), 0) {
			return nil, fail("score is NaN or Inf.")
		}
		if p.Kind == Normal {
			m.minScore = min(m.minScore, p.Score)
		}
	}
	if len(table.normal) == 0 {
		return nil, fail("no pieces are loaded.")
	}
	for piece, id := range table.normal {
		node := m.root
		for i := 0; i < len(piece); i++ {
			child := node.next[piece[i]]
			if child == nil {
				child = &trieNode{id: -1}
				if node.next == nil {
					node.next = map[byte]*trieNode{}
				}
				node.next[piece[i]] = child
			}
			node = child
		}
		node.id = id
	}
	return m, nil
}

func userDefinedScore(length int) float32 { return float32(0.1 * float64(length-1)) }

// encode computes the best-scoring segmentation path, scoring unknown characters below all normal pieces.
func (m *unigramModel) encode(normalized string) []encoded {
	if normalized == "" {
		return nil
	}
	type bestPathNode struct {
		id            int
		bestPathScore float32
		startsAt      int
	}
	size := len(normalized)
	unkScore := m.minScore - unkPenalty
	ends := make([]bestPathNode, size+1)
	for i := range ends {
		ends[i] = bestPathNode{id: -1, startsAt: -1}
	}
	const scoreResetThreshold = float32(100000.0)
	maxFrontier := 0
	for startsAt := 0; startsAt < size; {
		till := ends[startsAt].bestPathScore
		if till < -scoreResetThreshold || till > scoreResetThreshold {
			offset := till
			for i := startsAt; i <= maxFrontier; i++ {
				if i == startsAt || ends[i].startsAt != -1 {
					ends[i].bestPathScore -= offset
				}
			}
			till = 0
		}
		hasSingleNode := false
		mblen := min(oneCharLen(normalized[startsAt]), size-startsAt)
		node := m.root
		for keyPos := startsAt; keyPos < size; {
			node = node.next[normalized[keyPos]]
			keyPos++
			if node == nil {
				break
			}
			if node.id < 0 || m.kind(node.id) == Unused {
				continue
			}
			maxFrontier = max(maxFrontier, keyPos)
			target := &ends[keyPos]
			length := keyPos - startsAt
			score := m.pieces[node.id].Score
			if m.kind(node.id) == UserDefined {
				score = userDefinedScore(length)
			}
			candidate := score + till
			if target.startsAt == -1 || candidate > target.bestPathScore {
				target.bestPathScore, target.startsAt, target.id = candidate, startsAt, node.id
			}
			if !hasSingleNode && length == mblen {
				hasSingleNode = true
			}
		}
		if !hasSingleNode {
			maxFrontier = max(maxFrontier, startsAt+mblen)
			target := &ends[startsAt+mblen]
			candidate := unkScore + till
			if target.startsAt == -1 || candidate > target.bestPathScore {
				target.bestPathScore, target.startsAt, target.id = candidate, startsAt, m.unkID
			}
		}
		startsAt += mblen
	}
	var results []encoded
	for endsAt := size; endsAt > 0; {
		node := ends[endsAt]
		results = append(results, encoded{normalized[node.startsAt:endsAt], node.id, node.startsAt, endsAt})
		endsAt = node.startsAt
	}
	for i, j := 0, len(results)-1; i < j; i, j = i+1, j-1 {
		results[i], results[j] = results[j], results[i]
	}
	return results
}

// bpeModel segments text by iteratively merging the highest-scoring adjacent symbol pair.
type bpeModel struct{ *pieceTable }

type symbolPair struct {
	score       int32
	left, right int
	size        int
}

type agenda []symbolPair

func (a agenda) Len() int      { return len(a) }
func (a agenda) Swap(i, j int) { a[i], a[j] = a[j], a[i] }
func (a *agenda) Push(x any)   { *a = append(*a, x.(symbolPair)) }
func (a *agenda) Pop() any {
	old := *a
	top := old[len(old)-1]
	*a = old[:len(old)-1]
	return top
}

// Less orders higher-scoring pairs first, breaking ties by leftmost position.
func (a agenda) Less(i, j int) bool { return pairLess(a[j], a[i]) }

// pairLess returns true if h1 ranks below h2 by float score bits, breaking ties by smaller left index.
func pairLess(h1, h2 symbolPair) bool {
	i1, i2 := h1.score, h2.score
	if i1&i2 < 0 {
		return i1 > i2 || (i1 == i2 && h1.left > h2.left)
	}
	scoreLess := i1 < i2
	if i1^i2 < 0 {
		scoreLess = i1 < 0
	}
	return scoreLess || (i1 == i2 && h1.left > h2.left)
}

const maxBPEResegmentDepth = 100

// encode merges adjacent symbols in score order and recursively expands unused pieces into their constituent pairs.
func (m *bpeModel) encode(normalized string) []encoded {
	if normalized == "" {
		return nil
	}
	type symbol struct {
		prev, next int
		freeze     bool
		start, end int
	}
	var symbols []symbol
	for pos := 0; pos < len(normalized); {
		mblen, freeze := m.prefixMatch(normalized[pos:])
		s := symbol{prev: len(symbols) - 1, next: len(symbols) + 1, freeze: freeze, start: pos, end: pos + mblen}
		pos += mblen
		if pos >= len(normalized) {
			s.next = -1
		}
		symbols = append(symbols, s)
	}
	type split struct{ left, right int }
	revMerge := map[string]split{}
	queue := &agenda{}
	add := func(left, right int) {
		if left == -1 || right == -1 {
			return
		}
		l, r := symbols[left], symbols[right]
		if l.freeze || r.freeze {
			return
		}
		piece := normalized[l.start:r.end]
		id := m.pieceToIDNoReserved(piece)
		if id == m.unkID || m.isReservedID(id) {
			return
		}
		*queue = append(*queue, symbolPair{score: int32(math.Float32bits(m.pieces[id].Score)), left: left, right: right, size: len(piece)})
		if m.kind(id) == Unused {
			revMerge[piece] = split{l.end - l.start, r.end - r.start}
		}
	}
	for right := 1; right < len(symbols); right++ {
		add(right-1, right)
	}
	heap.Init(queue)
	push := func(left, right int) {
		before := queue.Len()
		add(left, right)
		if queue.Len() > before {
			heap.Fix(queue, queue.Len()-1)
		}
	}
	for queue.Len() > 0 {
		top := heap.Pop(queue).(symbolPair)
		l, r := &symbols[top.left], &symbols[top.right]
		if l.end == l.start || r.end == r.start || (l.end-l.start)+(r.end-r.start) != top.size {
			continue
		}
		l.end = r.end
		l.next = r.next
		if r.next >= 0 {
			symbols[r.next].prev = top.left
		}
		r.start, r.end = 0, 0
		push(l.prev, top.left)
		push(top.left, l.next)
	}
	var output []encoded
	var resegment func(start, end, depth int)
	resegment = func(start, end, depth int) {
		w := normalized[start:end]
		id := m.pieceToIDNoReserved(w)
		parts, merged := revMerge[w]
		if depth > maxBPEResegmentDepth || id == -1 || m.kind(id) != Unused || !merged {
			output = append(output, encoded{w, id, start, end})
			return
		}
		resegment(start, start+parts.left, depth+1)
		resegment(start+parts.left, end, depth+1)
	}
	for index := 0; index != -1; index = symbols[index].next {
		resegment(symbols[index].start, symbols[index].end, 0)
	}
	return output
}

// wordModel segments text into one piece per whitespace-delimited word.
type wordModel struct{ *pieceTable }

// encode splits normalized text on each space symbol, retaining the leading symbol on each word.
func (m *wordModel) encode(normalized string) []encoded {
	var output []encoded
	begin := 0
	for pos := 0; pos < len(normalized); {
		mblen := min(oneCharLen(normalized[pos]), len(normalized)-pos)
		if pos != 0 && normalized[pos:pos+mblen] == spaceSymbol {
			output = append(output, encoded{normalized[begin:pos], m.pieceToID(normalized[begin:pos]), begin, pos})
			begin = pos
		}
		pos += mblen
	}
	if begin < len(normalized) {
		output = append(output, encoded{normalized[begin:], m.pieceToID(normalized[begin:]), begin, len(normalized)})
	}
	return output
}

// charModel segments text into one piece per character or user-defined symbol.
type charModel struct{ *pieceTable }

func (m *charModel) encode(normalized string) []encoded {
	var output []encoded
	for pos := 0; pos < len(normalized); {
		mblen, _ := m.prefixMatch(normalized[pos:])
		output = append(output, encoded{normalized[pos : pos+mblen], m.pieceToID(normalized[pos : pos+mblen]), pos, pos + mblen})
		pos += mblen
	}
	return output
}

// newModel constructs the segmenter and piece table configured by spec.
func newModel(pieces []Piece, spec Spec) (segmenter, *pieceTable, error) {
	switch spec.Type {
	case BPE:
		table, err := newPieceTable(pieces, spec, false)
		if err != nil {
			return nil, nil, err
		}
		return &bpeModel{table}, table, nil
	case Word, Char:
		table, err := newPieceTable(pieces, spec, true)
		if err != nil {
			return nil, nil, err
		}
		if spec.Type == Word {
			return &wordModel{table}, table, nil
		}
		return &charModel{table}, table, nil
	}
	m, err := newUnigramModel(pieces, spec)
	if err != nil {
		return nil, nil, err
	}
	return m, m.pieceTable, nil
}
