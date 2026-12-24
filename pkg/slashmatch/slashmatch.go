// Package slashmatch ranks slash-command and skill completions and suggests next arguments from command usage strings.
package slashmatch

import (
	"cmp"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
)

// Limit caps the maximum number of command or skill results returned.
const Limit = 30

// MaxStacked is the maximum number of skills stacked on a single slash line.
const MaxStacked = 5

// Kind identifies the category of a slash-completion Item.
type Kind int

const (
	// Built-in command (all shown when browsing).
	Command Kind = iota
	// User, plugin, or project command (capped at Limit when browsing).
	Extra
	// Skill command, listed after regular commands.
	Skill
)

// Item represents a candidate slash command or skill.
type Item struct {
	// command name without leading slash
	Name    string
	Aliases []string
	// optional display label replacing Name
	Label string
	// short description
	About string
	Kind  Kind
	// bundled skill omitted from browsing until used
	Bundled bool
	// usage count for tie-breaking skills within the same match tier
	Uses int64
}

// Hit is a matched Item with its match Score (lower is better) and the matching Alias if it outranked Name/Label.
type Hit struct {
	Item
	Score float64
	Alias string
}

// split separates alphanumeric tokens, compiled on first use.
var split = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`[^a-z0-9]+`) })

// Normalize trims whitespace, strips leading slashes, and lowercases query.
func Normalize(query string) string {
	return strings.ToLower(strings.TrimLeft(strings.TrimSpace(query), "/"))
}

// Tokens returns the lowercased value followed by its individual alphanumeric words.
func Tokens(value string) []string {
	lowered := strings.ToLower(value)
	out := []string{lowered}
	for _, token := range split().Split(lowered, -1) {
		if token != "" {
			out = append(out, token)
		}
	}
	return out
}

// tiers defines match precedence: exact match, prefix match, and substring match.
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

// Fields returns the lowest matching tier score across fields plus offset, or +Inf if none match.
func Fields(fields []string, query string, offset float64) float64 {
	for _, tier := range tiers {
		if slices.ContainsFunc(fields, func(field string) bool { return tier.finds(field, query) }) {
			return offset + tier.bump
		}
	}
	return math.Inf(1)
}

// innerWord is the score for a query that starts a word inside a name, such as "se" in mcp-servers. It ranks after every name the
// query starts (1), since a person types a name from its start, and before a name that only contains the query (2).
const innerWord = 1.5

// named scores query against names: 0 when it is a whole name, 1 when it starts one, innerWord when it starts a word inside one, 2
// when a name contains it, or +Inf.
func named(names []string, query string) float64 {
	var whole, words []string
	for _, name := range names {
		if name == "" {
			continue
		}
		tokens := Tokens(name)
		whole = append(whole, tokens[0])
		words = append(words, tokens[1:]...)
	}
	score := Fields(whole, query, 0)
	if score > innerWord && slices.ContainsFunc(words, func(word string) bool { return strings.HasPrefix(word, query) }) {
		return innerWord
	}
	return score
}

// Score computes the best match tier for item against query (0-2 for names/aliases, 3-5 for About, or +Inf).
func Score(item Item, query string) float64 {
	names := append([]string{item.Name, item.Label}, item.Aliases...)
	return math.Min(named(names, query), Fields(Tokens(item.About), query, 3))
}

// alias returns the best matching alias if it outscores item's Name and Label, or "".
func alias(item Item, query string) string {
	best, by := named([]string{item.Name, item.Label}, query), ""
	for _, name := range item.Aliases {
		if s := named([]string{name}, query); s < best {
			best, by = s, name
		}
	}
	return by
}

// Rank filters and sorts items against fragment. Empty queries list all built-in Commands, up to Limit Extras, and used/custom Skills; non-empty queries return up to Limit Commands and Limit Skills ordered by Score.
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

// Words splits argument into completed words and the trailing word currently being typed.
func Words(argument string) (done []string, typing string) {
	fields := strings.Fields(argument)
	if len(fields) == 0 || strings.HasSuffix(argument, " ") || strings.HasSuffix(argument, "\t") {
		return fields, ""
	}
	return fields[:len(fields)-1], fields[len(fields)-1]
}

// Stack resolves consecutive skill tokens starting from first and reports whether another skill can still be appended up to MaxStacked.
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

// Slot represents a completion candidate at an argument position: either a literal Word or a typed placeholder Hole.
type Slot struct {
	Word string
	Hole string
}

// holeWords lists bracketed tokens treated as value placeholders rather than literal keywords, built on first use.
var holeWords = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"n": true, "name": true, "title": true, "id": true, "text": true, "words": true, "reason": true,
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
})

// joining reports whether word is a connector word indicating that an unbracketed sequence forms a single descriptive placeholder.
func joining(word string) bool {
	switch word {
	case "to", "or", "for", "of", "and", "with", "your", "the", "a", "on", "in":
		return true
	}
	return false
}

// node represents a parsed usage grammar element.
type node struct {
	word, hole string
	seq        []*node
	alts       []*node
	optional   *node
	many       bool
}

// parse compiles a command usage string into a grammar node.
func parse(usage string) *node {
	tokens := lex(usage)
	at := 0
	return choice(tokens, &at, "")
}

// lex splits usage into brackets, bars, ellipsis markers, angle-bracket placeholders, and words.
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
			// Keep tightly-joined bar choices like enable|disable as a single token.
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

// wordStart reports whether r can begin a usage word.
func wordStart(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '@'
}

// choice parses bar-separated alternatives until closing or end of tokens.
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
	// Promote known placeholder names inside spaced alternatives such as [n | fork n].
	holes := holeWords()
	for i, alt := range alts {
		if alt.word != "" && holes[strings.ToLower(alt.word)] {
			alts[i] = &node{hole: alt.word, many: alt.many}
		}
	}
	return &node{alts: alts}
}

// sequence parses consecutive usage elements until a bar or closing token.
func sequence(tokens []string, at *int, closing string) *node {
	n := &node{}
	holes := holeWords()
	for *at < len(tokens) && tokens[*at] != "|" && tokens[*at] != closing {
		token := tokens[*at]
		*at++
		var piece *node
		switch {
		case token == "[":
			inner := choice(tokens, at, "]")
			piece = &node{optional: inner}
			// Treat a single known placeholder word inside brackets as a hole.
			if inner.word != "" && holes[strings.ToLower(inner.word)] {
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
			// Angle-bracketed choices without spaces such as <json|md|html> represent literal options.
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
			// Promote known placeholder names inside compact alternatives such as [model|reset].
			var alts []*node
			for _, word := range strings.Split(token, "|") {
				if holes[strings.ToLower(word)] {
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
		// Treat placeholder words following a flag (--provider name) or subcommand (fork n) as holes.
		case len(n.seq) > 0 && strings.HasPrefix(n.seq[len(n.seq)-1].word, "--") && holes[strings.ToLower(token)],
			len(n.seq) == 1 && n.seq[0].word != "" && holes[strings.ToLower(token)]:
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

// phrased collapses multi-word sequences containing a joining word (such as "words to search") into a single placeholder hole.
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
		joined = joined || joining(strings.ToLower(piece.word))
	}
	return strings.Join(words, " "), seq[len(seq)-1].many, joined
}

// Next returns unique completion slots valid after words according to usage, in declaration order.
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

// walk advances matching positions for n starting at word index at, emitting valid next slots when reaching len(words).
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

// step evaluates a single non-repeating match of n from word index at.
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

// Argument modes a usage string can have, as a client's input box needs them.
const (
	// ModeNone is a command that takes nothing after its name.
	ModeNone = ""
	// ModeOptions is a command whose arguments all come from fixed words.
	ModeOptions = "options"
	// ModeText is a command whose arguments are free text.
	ModeText = "text"
	// ModeMixed is a command that takes fixed words and free text.
	ModeMixed = "mixed"
)

// Required reports whether usage needs an argument: no way of reading it accepts the command alone. "[list|add <name>]" needs none,
// and "<words>" and "add|remove <name>" need one.
func Required(usage string) bool {
	if strings.TrimSpace(usage) == "" {
		return false
	}
	return !slices.Contains(walk(parse(usage), nil, 0, func(Slot) {}), 0)
}

// Mode reports what kind of argument usage describes: fixed words, free text, both, or none. An option such as --global counts as a
// fixed word, and the value that follows it as free text.
func Mode(usage string) string {
	if strings.TrimSpace(usage) == "" {
		return ModeNone
	}
	words, holes := false, false
	var visit func(n *node)
	visit = func(n *node) {
		switch {
		case n == nil:
			return
		case n.word != "":
			words = true
		case n.hole != "":
			holes = true
		}
		visit(n.optional)
		for _, piece := range n.seq {
			visit(piece)
		}
		for _, alt := range n.alts {
			visit(alt)
		}
	}
	visit(parse(usage))
	switch {
	case words && holes:
		return ModeMixed
	case words:
		return ModeOptions
	case holes:
		return ModeText
	}
	return ModeNone
}
