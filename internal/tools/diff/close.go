package diff

import (
	"cmp"
	"slices"
)

// quickRatio returns an upper bound on similarity based on shared element counts.
func (m *Matcher[T]) quickRatio() float64 {
	full := map[T]int{}
	for _, elt := range m.b {
		full[elt]++
	}
	avail := map[T]int{}
	matched := 0
	for _, elt := range m.a {
		n, ok := avail[elt]
		if !ok {
			n = full[elt]
		}
		avail[elt] = n - 1
		if n > 0 {
			matched++
		}
	}
	return ratio(matched, len(m.a)+len(m.b))
}

// realQuickRatio returns an upper bound on similarity based solely on sequence lengths.
func (m *Matcher[T]) realQuickRatio() float64 {
	return ratio(min(len(m.a), len(m.b)), len(m.a)+len(m.b))
}

func ratio(matched, total int) float64 {
	if total == 0 {
		return 1
	}
	return 2 * float64(matched) / float64(total)
}

// Close returns up to n candidates matching word with ratio >= cutoff, ordered best first.
func Close(word string, candidates []string, n int, cutoff float64) []string {
	type scored struct {
		text  string
		score float64
	}
	var found []scored
	for _, candidate := range candidates {
		m := Runes(candidate, word)
		if m.realQuickRatio() < cutoff || m.quickRatio() < cutoff {
			continue
		}
		if score := m.Ratio(); score >= cutoff {
			found = append(found, scored{candidate, score})
		}
	}
	slices.SortStableFunc(found, func(x, y scored) int { return cmp.Or(cmp.Compare(y.score, x.score), cmp.Compare(y.text, x.text)) })
	out := make([]string, 0, min(n, len(found)))
	for _, s := range found[:min(n, len(found))] {
		out = append(out, s.text)
	}
	return out
}
