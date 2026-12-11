package cards

import (
	"slices"
	"strings"
	"unicode"
)

// fuzzyBoundary lists the separators after which a match starts a new word.
const fuzzyBoundary = "-_/. "

// fuzzy scores rows against lower case query terms. It reuses its rune buffers from one row to the next, so ranking a long list as
// a person types allocates little.
type fuzzy struct {
	terms [][]rune
	// runes and lower hold each text of the row being scored, as written and in lower case; texts counts the ones in use.
	runes, lower [][]rune
	texts        int
}

// newFuzzy prepares to score rows against terms, which must be lower case.
func newFuzzy(terms []string) *fuzzy {
	f := &fuzzy{terms: make([][]rune, len(terms))}
	for i, term := range terms {
		f.terms[i] = []rune(term)
	}
	return f
}

// add adds one searchable text to the row being scored.
func (f *fuzzy) add(text string) {
	if f.texts == len(f.runes) {
		f.runes, f.lower = append(f.runes, nil), append(f.lower, nil)
	}
	runes, lower := f.runes[f.texts][:0], f.lower[f.texts][:0]
	for _, r := range text {
		runes, lower = append(runes, r), append(lower, unicode.ToLower(r))
	}
	f.runes[f.texts], f.lower[f.texts] = runes, lower
	f.texts++
}

// score scores the texts added since the last call and starts the next row. Each term must be a subsequence of at least one text,
// its best score counts, and the row's score is the sum. It reports false when a term matches no text. Higher scores rank first.
func (f *fuzzy) score() (float64, bool) {
	texts := f.texts
	f.texts = 0
	total := 0.0
	for _, term := range f.terms {
		best, found := 0.0, false
		for i := range texts {
			if score, ok := fuzzyToken(f.runes[i], f.lower[i], term); ok && (!found || score > best) {
				best, found = score, true
			}
		}
		if !found {
			return 0, false
		}
		total += best
	}
	return total, true
}

// fuzzyToken scores a lower case token against a target, given as written and in lower case, as a subsequence: every matched rune
// scores, adjacent runes and runes that start a word score more, gaps cost a little, a match at the start or a whole prefix scores
// more, an exact match dominates, and shorter targets win ties.
func fuzzyToken(target, lower, token []rune) (float64, bool) {
	score, prev, first := 0.0, -1, -1
	for _, r := range token {
		at := -1
		for i := prev + 1; i < len(lower); i++ {
			if lower[i] == r {
				at = i
				break
			}
		}
		if at < 0 {
			return 0, false
		}
		if first < 0 {
			first = at
		}
		score++
		switch {
		case prev >= 0 && at == prev+1:
			score += 5
		case prev >= 0:
			score -= float64(min(at-prev-1, 3))
		}
		if fuzzyStarts(target, at) {
			score += 3
		}
		if at == 0 {
			score += 5
		}
		prev = at
	}
	if len(token) > 0 && first == 0 && prev == len(token)-1 {
		score += 8
	}
	if slices.Equal(lower, token) {
		score += 20
	}
	return score - float64(len(lower))*0.01, true
}

// fuzzyStarts reports whether the rune at i starts a word: the first rune, a rune after a separator, or an upper case rune after a
// lower case one.
func fuzzyStarts(target []rune, i int) bool {
	if i == 0 {
		return true
	}
	before, at := target[i-1], target[i]
	return strings.ContainsRune(fuzzyBoundary, before) || unicode.ToLower(before) == before && unicode.IsUpper(at)
}
