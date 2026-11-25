package gateway

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Most people a chat keeps by name for a reply to call
const peopleKept = 200

// Spans of Markdown where nothing calls anyone: blocks and spans of code, and links
var uncalled = regexp.MustCompile("(?s)```.*?```|`[^`\n]+`|\\[[^\\]\n]+\\]\\([^)\n]+\\)")

// Takes note of who wrote in the chat, so a reply that calls them by name tells them where the app has mentions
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

// Puts the person first among the people of the chat, by what they are called now; true when that changed what is kept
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

// Who wrote in the chat as far as the host knows: those of the thread, of the chat it is in, and the people of its chats that talk to
// sessions, each once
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

// What a person is called by after an at sign: their name, each of their handles and their id
func callable(person Person) []string {
	var out []string
	for _, name := range append([]string{person.Name, person.ID}, person.Aliases...) {
		if name = strings.TrimPrefix(strings.TrimSpace(name), "@"); name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// Whether the character goes on a word, so an at sign right after it, as in an address of mail, calls nobody
func wordy(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

// People the Markdown calls in the chat, each by the words that call them: an at sign and the name, a handle or the id of someone who
// wrote in the chat, in any case, outside code and links, with no letter of a word right before the sign or right after the name. The
// longest name that fits wins, so @Ann Lee calls Ann Lee rather than Ann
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

// The mentions whose words the text holds, for one message of a reply posted in parts
func within(mentions []Mention, text string) []Mention {
	var out []Mention
	for _, mention := range mentions {
		if strings.Contains(text, mention.Text) {
			out = append(out, mention)
		}
	}
	return out
}
