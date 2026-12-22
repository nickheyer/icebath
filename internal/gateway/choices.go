package gateway

import (
	"fmt"
	"strings"

	"golang.org/x/text/width"
)

// displayWidth counts the columns text takes, with wide and full-width East Asian characters taking two: chat clients clip button labels
// by width, so a 25-character Korean label is as wide as 50 Latin ones.
func displayWidth(text string) int {
	columns := 0
	for _, r := range text {
		switch width.LookupRune(r).Kind() {
		case width.EastAsianWide, width.EastAsianFullwidth:
			columns += 2
		default:
			columns++
		}
	}
	return columns
}

// numberedChoices lists choices as "1. choice" lines. When the list measures more than most (0 means no bound), every line stays, since a
// button whose line was cut cannot be answered: long choices lose their middle, keeping start and end so choices sharing a long opening
// still differ, and a choice whose first difference from its nearest sibling falls in the cut keeps a window around it too.
func numberedChoices(choices []string, most int, measure func(string) int) string {
	texts := make([][]rune, len(choices))
	each := 0
	for i, choice := range choices {
		texts[i] = []rune(strings.TrimSpace(choice))
		each = max(each, len(texts[i]))
	}
	render := func(items [][]rune) string {
		var out strings.Builder
		for i, item := range items {
			if i > 0 {
				out.WriteByte('\n')
			}
			fmt.Fprintf(&out, "%d. %s", i+1, string(item))
		}
		return out.String()
	}
	out := render(texts)
	if most <= 0 {
		return out
	}
	prefix := make([][]int, len(texts))
	for i := range texts {
		prefix[i] = make([]int, len(texts))
		for j := range texts {
			prefix[i][j] = commonRunes(texts[i], texts[j])
		}
	}
	for measure(out) > most && each > 1 {
		each = max(min(each-1, each*4/5), 1)
		out = render(distinctShortenings(texts, each, prefix))
	}
	return out
}

// commonRunes returns the length of the common prefix of a and b.
func commonRunes(a, b []rune) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

// distinctShortenings shortens every text to about each characters while keeping distinct choices distinct where room allows: each
// first keeps a window around where it differs from its nearest sibling, and choices whose windows still read the same are cut again
// with one shared window around the group's earliest difference until they part.
func distinctShortenings(texts [][]rune, each int, prefix [][]int) [][]rune {
	out := make([][]rune, len(texts))
	for i, text := range texts {
		nearest := 0
		for j, shared := range prefix[i] {
			if j != i {
				nearest = max(nearest, shared)
			}
		}
		out[i] = shortenChoice(text, each, nearest)
	}
	for range texts {
		groups := map[string][]int{}
		var order []string
		for i, line := range out {
			key := string(line)
			if _, ok := groups[key]; !ok {
				order = append(order, key)
			}
			groups[key] = append(groups[key], i)
		}
		clashed := false
		for _, key := range order {
			group := groups[key]
			shared, distinct := -1, false
			for _, a := range group {
				for _, b := range group {
					if string(texts[a]) != string(texts[b]) {
						distinct = true
						if shared < 0 || prefix[a][b] < shared {
							shared = prefix[a][b]
						}
					}
				}
			}
			if !distinct {
				continue
			}
			clashed = true
			for _, i := range group {
				out[i] = shortenChoice(texts[i], each, shared)
			}
		}
		if !clashed {
			break
		}
	}
	return out
}

// shortenChoice returns text in about each characters: start and end around an ellipsis, or, when anchor (where it first differs from
// its nearest sibling) would fall in the cut, start, a window around anchor, and end.
func shortenChoice(text []rune, each, anchor int) []rune {
	if len(text) <= each {
		return text
	}
	trimmed := func(parts ...[]rune) []rune {
		var out []rune
		for i, part := range parts {
			piece := string(part)
			switch {
			case i == 0:
				piece = strings.TrimRight(piece, " \t")
			case i == len(parts)-1:
				piece = strings.TrimLeft(piece, " \t")
			default:
				piece = strings.TrimSpace(piece)
			}
			if i > 0 {
				out = append(out, '\u2026')
			}
			out = append(out, []rune(piece)...)
		}
		return out
	}
	head, tail := (each+1)/2, each/2
	if anchor < head || anchor >= len(text)-tail {
		return trimmed(text[:head], text[len(text)-tail:])
	}
	head, tail = each/4, each/4
	window := each - head - tail
	start := min(max(anchor-window/2, head+1), len(text)-tail-window-1)
	if start <= head {
		return trimmed(text[:(each+1)/2], text[len(text)-each/2:])
	}
	return trimmed(text[:head], text[start:start+window], text[len(text)-tail:])
}

// clipText returns text within limit units of measure, marking a cut with an ellipsis, which takes the room measure counts for it.
// It returns nothing when limit has no room for the ellipsis.
func clipText(text string, limit int, measure func(string) int) string {
	if measure(text) <= limit {
		return text
	}
	const mark = "\u2026"
	room := limit - measure(mark)
	if room < 0 {
		return ""
	}
	runes := []rune(text)
	cut := runes[:min(len(runes), room)]
	for len(cut) > 0 && measure(string(cut)) > room {
		cut = cut[:len(cut)-1]
	}
	return string(cut) + mark
}

// choiceText returns head followed by the numbered list of choices within limit (0 means no bound). The list is reserved first, at
// least half of limit, and head is cut to what is left, so every numbered button keeps its line however long the question is.
func choiceText(head string, choices []string, limit int, measure func(string) int) string {
	if limit <= 0 {
		return head + "\n\n" + numberedChoices(choices, 0, measure)
	}
	room := max(limit-2-measure(head), limit/2)
	listed := numberedChoices(choices, room, measure)
	return clipText(head, max(0, limit-2-measure(listed)), measure) + "\n\n" + listed
}
