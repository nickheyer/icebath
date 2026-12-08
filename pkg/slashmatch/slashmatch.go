// Package slashmatch is what a slash line offers as it is typed: the commands a fragment finds anywhere in their names, their aliases and
// their descriptions, ranked by alpha's tiers (an exact word, then the start of one, then anywhere, a description after every name), the
// skills after the commands by how much they were used, and what may come after a command's name as its usage writes it: the fixed words
// of its subcommands and arguments, and the holes its feature fills with live values. It reads nothing
package slashmatch

import (
	"cmp"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// Most rows of commands, and of skills, a search offers
const Limit = 30

// Most skills one line loads, the first among them, as alpha stacks them
const MaxStacked = 5

// What an entry of the slash list is
type Kind int

const (
	// One of icebath's own commands, every one of which a list browsing every command shows
	Command Kind = iota
	// A command a person, an extension or a project brings, which a list browsing every command shows the first of alone
	Extra
	// A command that loads a skill or a bundle of skills, listed after the commands
	Skill
)

// One entry of the slash list
type Item struct {
	// Without its slash
	Name    string
	Aliases []string
	// What the row shows in place of the name, when it shows something else
	Label string
	// What it does, a phrase
	About string
	Kind  Kind
	// A skill shipped with icebath, which a list browsing every command leaves out until it was used
	Bundled bool
	// How often it was used, the more used first among the skills of one tier
	Uses int64
}

// An entry the typed fragment finds, with its tier, lower first, and the alias it found it by when an alias matched better than the name
type Hit struct {
	Item
	Score float64
	Alias string
}

// Words of a slash field split at every run of what is no letter or digit
var split = regexp.MustCompile(`[^a-z0-9]+`)

// A slash query as it is matched: trimmed, its leading slashes gone, lower case
func Normalize(query string) string {
	return strings.ToLower(strings.TrimLeft(strings.TrimSpace(query), "/"))
}

// The search tokens of a field: the whole of it in lower case, then each of its words
func Tokens(value string) []string {
	lowered := strings.ToLower(value)
	out := []string{lowered}
	for _, token := range split.Split(lowered, -1) {
		if token != "" {
			out = append(out, token)
		}
	}
	return out
}

// Tiers of a field against the query, in the order they are tried: the field is the query, starts with it, holds it
var tiers = []struct {
	bump  float64
	finds func(field, query string) bool
}{
	{0, func(field, query string) bool { return field == query || "/"+field == query }},
	{1, func(field, query string) bool {
		return strings.HasPrefix(field, query) || strings.HasPrefix("/"+field, query)
	}},
	{2, func(field, query string) bool { return strings.Contains(field, query) }},
}

// Best tier of any of the fields plus the offset, infinity when none finds the query
func Fields(fields []string, query string, offset float64) float64 {
	for _, tier := range tiers {
		if slices.ContainsFunc(fields, func(field string) bool { return tier.finds(field, query) }) {
			return offset + tier.bump
		}
	}
	return math.Inf(1)
}

// Tier of an entry against a normalized query: its name, label and aliases from 0, its description from 3; infinity on a miss
func Score(item Item, query string) float64 {
	var named []string
	for _, field := range append([]string{item.Name, item.Label}, item.Aliases...) {
		if field != "" {
			named = append(named, Tokens(field)...)
		}
	}
	return math.Min(Fields(named, query, 0), Fields(Tokens(item.About), query, 3))
}

// The alias of the entry that finds the query in a better tier than its name and label do, empty when none does
func alias(item Item, query string) string {
	own := Fields(append(Tokens(item.Name), Tokens(item.Label)...), query, 0)
	best, by := own, ""
	for _, name := range item.Aliases {
		if s := Fields(Tokens(name), query, 0); s < best {
			best, by = s, name
		}
	}
	return by
}

// Entries the fragment typed after the slash finds, as alpha's list ranks them. A fragment of nothing browses: every command of icebath in
// the order given, the first Limit of the others, then the skills by use and name with those shipped with icebath and never used left out.
// A fragment searches: the entries it finds by tier, those of one tier in the order given, the first Limit of the commands, then the first
// Limit of the skills by tier, use and name
func Rank(items []Item, fragment string) []Hit {
	query := Normalize(fragment)
	browsing := query == ""
	var commands, extras, skills []Hit
	for _, item := range items {
		hit := Hit{Item: item}
		if !browsing {
			if hit.Score = Score(item, query); math.IsInf(hit.Score, 1) {
				continue
			}
			hit.Alias = alias(item, query)
		}
		switch {
		case item.Kind == Skill:
			if browsing && item.Bundled && item.Uses <= 0 {
				continue
			}
			skills = append(skills, hit)
		case browsing && item.Kind == Extra:
			extras = append(extras, hit)
		default:
			commands = append(commands, hit)
		}
	}
	byScore := func(a, b Hit) int { return cmp.Compare(a.Score, b.Score) }
	slices.SortStableFunc(commands, byScore)
	slices.SortStableFunc(skills, func(a, b Hit) int {
		return cmp.Or(byScore(a, b), cmp.Compare(b.Uses, a.Uses), strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)))
	})
	var out []Hit
	if browsing {
		out = append(commands, extras[:min(len(extras), Limit)]...)
	} else {
		out = commands[:min(len(commands), Limit)]
	}
	return append(out, skills[:min(len(skills), Limit)]...)
}

// The words of a slash line after its name: those done, and the one being typed, empty after a space
func Words(argument string) (done []string, typing string) {
	fields := strings.Fields(argument)
	if len(fields) == 0 || strings.HasSuffix(argument, " ") || strings.HasSuffix(argument, "\t") {
		return fields, ""
	}
	return fields[:len(fields)-1], fields[len(fields)-1]
}

// Skills a skill's line loads: the first, then each token after its name that names a skill, as skill finds it. true while every token
// names a skill not named before and the line may stack one more, MaxStacked counting the first
func Stack(first string, tokens []string, skill func(token string) (key string, ok bool)) ([]string, bool) {
	seen := []string{first}
	for _, token := range tokens {
		key, ok := skill(strings.TrimLeft(token, "/"))
		if !ok || slices.Contains(seen, key) {
			return seen, false
		}
		seen = append(seen, key)
	}
	return seen, len(seen) < MaxStacked
}

// What may come at the place of a slash line's argument: a word written in the command's usage, or a hole its feature fills, by its name
type Slot struct {
	Word string
	Hole string
}

// Holes of a usage written as a word alone in its brackets, such as [name] or [n], rather than in angle brackets: every other word alone
// in brackets is a word typed as it is, such as [all] or [setup]
var holeWords = map[string]bool{"n": true, "name": true, "title": true, "id": true, "text": true, "words": true, "reason": true,
	"description": true, "goal": true, "style": true, "concept": true, "target": true, "channel": true, "store": true, "port": true,
	"tag": true, "branch": true, "dir": true,
	"file": true, "filename": true, "folder": true, "path": true, "prompt": true, "message": true, "question": true, "task": true,
	"notes": true, "instruction": true, "instructions": true, "profile": true, "program": true, "place": true, "page": true, "lines": true,
	"days": true, "section": true, "interval": true, "focus": true, "topic": true, "label": true, "address": true, "source": true,
	"code": true, "number": true, "count": true, "limit": true, "minutes": true, "seconds": true, "time": true, "when": true, "url": true,
	"value": true, "key": true, "query": true, "model": true, "provider": true, "language": true, "skill": true, "server": true,
	"extension": true, "log": true, "tool": true, "group": true, "service": true, "app": true, "command": true, "area": true,
	"check": true, "terminal": true, "step": true, "filter": true, "level": true, "chars": true, "characters": true, "member": true,
	"room": true, "symbol": true, "category": true, "device": true, "bot": true, "project": true, "pages": true, "verb": true, "what": true}

// Words that join the plain words of a phrase saying what is typed at a place, such as [words to search] or [area or check...]
var joining = map[string]bool{"to": true, "or": true, "for": true, "of": true, "and": true, "with": true, "your": true, "the": true,
	"a": true, "on": true, "in": true}

// One piece of a usage: a word, a hole, a sequence, a choice of sequences, or an optional part. Many when it may repeat
type node struct {
	word, hole string
	seq        []*node
	alts       []*node
	optional   *node
	many       bool
}

// Reads a usage the way the tree writes them: words, holes in angle brackets or @profile, optional parts in square brackets, choices split
// by |, and a piece followed by ... or U+2026 that may repeat
func parse(usage string) *node {
	tokens := lex(usage)
	at := 0
	return choice(tokens, &at, "")
}

// Tokens of a usage: brackets, bars, the marks of repetition, holes in angle brackets whole, and words
func lex(usage string) []string {
	var out []string
	runes := []rune(usage)
	for i := 0; i < len(runes); {
		r := runes[i]
		switch {
		case unicode.IsSpace(r):
			i++
		case strings.ContainsRune("[]|", r):
			out = append(out, string(r))
			i++
		case r == '\u2026':
			out = append(out, "...")
			i++
		case r == '.' && i+2 < len(runes) && runes[i+1] == '.' && runes[i+2] == '.':
			out = append(out, "...")
			i += 3
		case r == '<':
			end := i + 1
			for end < len(runes) && runes[end] != '>' {
				end++
			}
			out = append(out, string(runes[i:min(end+1, len(runes))]))
			i = end + 1
		default:
			// Words joined by bars with no space between them, such as enable|disable, are one choice the pieces after them follow
			end := i
			for end < len(runes) && !unicode.IsSpace(runes[end]) && !strings.ContainsRune("[]<\u2026", runes[end]) &&
				!(runes[end] == '|' && (end+1 == len(runes) || !wordStart(runes[end+1]))) &&
				!(runes[end] == '.' && end+2 < len(runes) && runes[end+1] == '.' && runes[end+2] == '.') {
				end++
			}
			out = append(out, string(runes[i:end]))
			i = end
		}
	}
	return out
}

// Whether the rune may start a word of a usage
func wordStart(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '@'
}

// Sequences split by bars until the closing token, as one choice
func choice(tokens []string, at *int, closing string) *node {
	alts := []*node{sequence(tokens, at, closing)}
	for *at < len(tokens) && tokens[*at] == "|" {
		*at++
		alts = append(alts, sequence(tokens, at, closing))
	}
	if *at < len(tokens) && tokens[*at] == closing {
		*at++
	}
	if len(alts) == 1 {
		return alts[0]
	}
	// A choice may name what is typed in one of its places with spaces around its bars too, as [n | fork n] does
	for i, alt := range alts {
		if alt.word != "" && holeWords[strings.ToLower(alt.word)] {
			alts[i] = &node{hole: alt.word, many: alt.many}
		}
	}
	return &node{alts: alts}
}

// Pieces until a bar or the closing token
func sequence(tokens []string, at *int, closing string) *node {
	n := &node{}
	for *at < len(tokens) && tokens[*at] != "|" && tokens[*at] != closing {
		token := tokens[*at]
		*at++
		var piece *node
		switch {
		case token == "[":
			inner := choice(tokens, at, "]")
			piece = &node{optional: inner}
			// A word alone in brackets that names what is typed there is a hole
			if inner.word != "" && holeWords[strings.ToLower(inner.word)] {
				piece = &node{optional: &node{hole: inner.word}}
			}
		case token == "]":
			continue
		case token == "...":
			if len(n.seq) > 0 {
				n.seq[len(n.seq)-1].many = true
			}
			continue
		case strings.HasPrefix(token, "<"):
			name := strings.TrimSuffix(strings.TrimPrefix(token, "<"), ">")
			// Choices of words in angle brackets, such as <json|md|html>, are words to type
			if strings.Contains(name, "|") && !strings.Contains(name, " ") {
				var alts []*node
				for _, word := range strings.Split(name, "|") {
					alts = append(alts, &node{word: word})
				}
				piece = &node{alts: alts}
			} else {
				piece = &node{hole: name}
			}
		case strings.Contains(token, "|"):
			// A choice may name what is typed in one of its places, as [model|reset] does
			var alts []*node
			for _, word := range strings.Split(token, "|") {
				if holeWords[strings.ToLower(word)] {
					alts = append(alts, &node{hole: word})
				} else {
					alts = append(alts, &node{word: word})
				}
			}
			piece = &node{alts: alts}
		case strings.HasPrefix(token, "@"):
			piece = &node{hole: token}
		case len(token) == 1 && unicode.IsUpper([]rune(token)[0]):
			piece = &node{hole: token}
		// What an option takes after it, as --provider name writes it, and what a word takes right after it, as fork n and focus topic
		// write it, is a hole
		case len(n.seq) > 0 && strings.HasPrefix(n.seq[len(n.seq)-1].word, "--") && holeWords[strings.ToLower(token)],
			len(n.seq) == 1 && n.seq[0].word != "" && holeWords[strings.ToLower(token)]:
			piece = &node{hole: token}
		default:
			piece = &node{word: token}
		}
		n.seq = append(n.seq, piece)
	}
	if phrase, many, ok := phrased(n.seq); ok {
		return &node{hole: phrase, many: many}
	}
	if len(n.seq) == 1 {
		return n.seq[0]
	}
	return n
}

// The phrase plain words say together where they are two or more, none an option, and one of them joins the others, such as words to
// search: one hole named by the phrase, that repeats when its last word does
func phrased(seq []*node) (string, bool, bool) {
	if len(seq) < 2 {
		return "", false, false
	}
	words := make([]string, len(seq))
	joined := false
	for i, piece := range seq {
		if piece.word == "" || strings.HasPrefix(piece.word, "-") {
			return "", false, false
		}
		words[i] = piece.word
		joined = joined || joining[strings.ToLower(piece.word)]
	}
	return strings.Join(words, " "), seq[len(seq)-1].many, joined
}

// What the usage offers after the words typed: every word and hole that may come next, in the order the usage writes them, each once. A
// word typed that the usage has no place for leaves nothing to offer
func Next(usage string, words []string) []Slot {
	var slots []Slot
	seen := map[Slot]bool{}
	add := func(slot Slot) {
		if !seen[slot] {
			seen[slot] = true
			slots = append(slots, slot)
		}
	}
	walk(parse(usage), words, 0, add)
	return slots
}

// Places after the piece matched the words from the place given, offering what may come where the words end
func walk(n *node, words []string, at int, offer func(Slot)) []int {
	ends := step(n, words, at, offer)
	if !n.many {
		return ends
	}
	// A repeating piece matches again from each end position until it stops advancing
	all, frontier := slices.Clone(ends), ends
	for len(frontier) > 0 {
		var further []int
		for _, from := range frontier {
			for _, end := range step(n, words, from, offer) {
				if end > from && !slices.Contains(all, end) {
					all = append(all, end)
					further = append(further, end)
				}
			}
		}
		frontier = further
	}
	return all
}

// Places after one match of the piece from the place given
func step(n *node, words []string, at int, offer func(Slot)) []int {
	switch {
	case n.word != "":
		if at == len(words) {
			offer(Slot{Word: n.word})
			return nil
		}
		if strings.EqualFold(words[at], n.word) {
			return []int{at + 1}
		}
		return nil
	case n.hole != "":
		if at == len(words) {
			offer(Slot{Hole: n.hole})
			return nil
		}
		// A profile hole accepts only a word starting with @. Any other hole accepts any word except an option or a word starting with @
		if strings.HasPrefix(n.hole, "@") != strings.HasPrefix(words[at], "@") || strings.HasPrefix(words[at], "--") {
			return nil
		}
		return []int{at + 1}
	case n.optional != nil:
		return unique(append([]int{at}, walk(n.optional, words, at, offer)...))
	case n.alts != nil:
		var ends []int
		for _, alt := range n.alts {
			ends = append(ends, walk(alt, words, at, offer)...)
		}
		return unique(ends)
	}
	places := []int{at}
	for _, piece := range n.seq {
		var next []int
		for _, place := range places {
			next = append(next, walk(piece, words, place, offer)...)
		}
		places = unique(next)
		if len(places) == 0 {
			return nil
		}
	}
	return places
}

func unique(places []int) []int {
	slices.Sort(places)
	return slices.Compact(places)
}
