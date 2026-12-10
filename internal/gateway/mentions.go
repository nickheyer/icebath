package gateway

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// peopleKept is the maximum number of recent participants remembered per chat for @mention matching.
const peopleKept = 200

// uncalled matches Markdown code blocks, inline code spans, and links excluded from @mention scanning.
var uncalled = regexp.MustCompile("(?s)```.*?```|`[^`\n]+`|\\[[^\\]\n]+\\]\\([^)\n]+\\)")

// met records person as the most recent participant in chat for @mention resolution.
func (g *Gateway) met(ctx context.Context, link *Link, chat Chat, person Person) {
	if person.ID == "" {
		return
	}
	p := g.place(ctx, link, chat)
	p.mu.Lock()
	changed := p.meet(person)
	p.mu.Unlock()
	if changed {
		g.keepPlace(ctx, link, p)
	}
}

// meet moves person to the front of p.People, returning true if the list changed.
func (p *place) meet(person Person) bool {
	person = Person{ID: person.ID, Name: person.Name, Aliases: slices.Clone(person.Aliases), Bot: person.Bot}
	at := slices.IndexFunc(p.People, func(known Person) bool { return known.ID == person.ID })
	if at == 0 && p.People[0].Name == person.Name && slices.Equal(p.People[0].Aliases, person.Aliases) {
		return false
	}
	if at > 0 {
		p.People = slices.Delete(p.People, at, at+1)
	} else if at == 0 {
		p.People = p.People[1:]
	}
	p.People = slices.Insert(p.People, 0, person)
	if len(p.People) > peopleKept {
		p.People = p.People[:peopleKept]
	}
	return true
}

// people returns known participants for chat (thread, parent chat, and active routes) without duplicates.
func (g *Gateway) people(ctx context.Context, link *Link, chat Chat) []Person {
	var out []Person
	add := func(person Person) {
		if person.ID != "" && !slices.ContainsFunc(out, func(known Person) bool { return known.ID == person.ID }) {
			out = append(out, person)
		}
	}
	root := chat
	root.Thread, root.Topic = "", ""
	for _, at := range []Chat{chat, root} {
		p := g.place(ctx, link, at)
		p.mu.Lock()
		for _, person := range p.People {
			add(person)
		}
		p.mu.Unlock()
		if chat.Thread == "" {
			break
		}
	}
	for _, r := range g.known(link) {
		r.mu.Lock()
		user, there := r.User, r.Chat.ID == chat.ID
		r.mu.Unlock()
		if there {
			add(user)
		}
	}
	return out
}

// callable returns trimmed mention identifiers (name, ID, and aliases) for person without leading @.
func callable(person Person) []string {
	var out []string
	for _, name := range append([]string{person.Name, person.ID}, person.Aliases...) {
		if name = strings.TrimPrefix(strings.TrimSpace(name), "@"); name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// wordy reports whether r is a word character (letter, digit, or underscore) that blocks adjacent @mentions.
func wordy(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

// calls scans markdown outside code and links for @mentions matching chat participants, preferring the longest match.
func (g *Gateway) calls(ctx context.Context, link *Link, chat Chat, markdown string) []Mention {
	if !strings.Contains(markdown, "@") {
		return nil
	}
	people := g.people(ctx, link, chat)
	if len(people) == 0 {
		return nil
	}
	text := uncalled.ReplaceAllStringFunc(markdown, func(span string) string { return strings.Repeat(" ", len(span)) })
	var out []Mention
	for i := 0; i < len(text); i++ {
		if text[i] != '@' {
			continue
		}
		if before, _ := utf8.DecodeLastRuneInString(text[:i]); i > 0 && (wordy(before) || before == '/') {
			continue
		}
		rest := text[i+1:]
		longest, called := 0, Person{}
		for _, person := range people {
			for _, name := range callable(person) {
				if len(name) <= longest || len(rest) < len(name) || !strings.EqualFold(rest[:len(name)], name) {
					continue
				}
				if after, _ := utf8.DecodeRuneInString(rest[len(name):]); len(rest) > len(name) && wordy(after) {
					continue
				}
				longest, called = len(name), person
			}
		}
		if longest == 0 {
			continue
		}
		mention := Mention{Person: called, Text: markdown[i : i+1+longest]}
		if !slices.ContainsFunc(out, func(known Mention) bool { return known.Person.ID == mention.Person.ID && known.Text == mention.Text }) {
			out = append(out, mention)
		}
		i += longest
	}
	return out
}

// within filters mentions to those appearing in text for multi-part reply delivery.
func within(mentions []Mention, text string) []Mention {
	var out []Mention
	for _, mention := range mentions {
		if strings.Contains(text, mention.Text) {
			out = append(out, mention)
		}
	}
	return out
}
