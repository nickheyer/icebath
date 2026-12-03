package slash

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Mark a usage error of a command starts with, which Answered reads as the command's answer
const usageMark = "⚠"

// Whether the word asks for help: help, -h, --help or ?, in any case
func Helping(word string) bool {
	switch strings.ToLower(word) {
	case "help", "-h", "--help", "?":
		return true
	}
	return false
}

// Whether the words after a verb ask what it takes: -h or --help first, or --help among its options before a -- that ends them, and before
// the text of a verb that takes the rest of the line after its first raw words as its text, every word not led by a dash counted as one
// of those, so no text is ever read as asking
func Asked(words []strs.Word, raw int) bool {
	read := 0
	for i, word := range words {
		switch {
		case word.Text == "--", raw > 0 && read >= raw:
			return false
		case word.Text == "--help", i == 0 && word.Text == "-h":
			return true
		case !strings.HasPrefix(word.Text, "-"):
			read++
		}
	}
	return false
}

// Options a verb of a command takes, each a list of names separated by spaces: those that stand alone, those that take one value, and
// those that take one each time they are given
type Options struct {
	Flags, Values, Lists string
	// Words of its own after which the rest of the line is its text as typed, options and all; none for zero
	Raw int
}

// What a verb of a command was given: the words that are no option, in order, and its options by name, each with the values given it in
// order
type Given struct {
	Words   []string
	options map[string][]string
	// Line the words were typed in, and where each of the words lies in it with its quotes
	line  string
	spans [][2]int
	// Command and usage of the verb, which a usage error names
	command, usage string
}

// Takes the words after the verb of the command apart by the options it takes: --name with its value as the next word or after =, a name
// that stands alone with none, and every other word in order among the words. -- ends the options, and so do the words of a verb that
// takes the rest of the line as its text once the words before its text are read. The verb is empty for a command that has none. A usage
// error the person reads for an option the verb does not take, one given a value it stands without, or one given none it needs
func Parse(command, verb, usage string, takes Options, line string, words []strs.Word) (Given, error) {
	flags, values, lists := strings.Fields(takes.Flags), strings.Fields(takes.Values), strings.Fields(takes.Lists)
	// Whether the word names an option the verb takes, so it is no value of the option before it
	option := func(word string) bool {
		named, ok := strings.CutPrefix(word, "--")
		name, _, _ := strings.Cut(named, "=")
		return ok && (slices.Contains(flags, name) || slices.Contains(values, name) || slices.Contains(lists, name))
	}
	given := Given{options: map[string][]string{}, line: line, command: command, usage: usage}
	keep := func(word strs.Word) {
		given.Words, given.spans = append(given.Words, word.Text), append(given.spans, [2]int{word.Start, word.End})
	}
	for i := 0; i < len(words); i++ {
		word := words[i].Text
		if text := takes.Raw > 0 && len(given.Words) >= takes.Raw; text || word == "--" {
			if !text {
				i++
			}
			for _, rest := range words[i:] {
				keep(rest)
			}
			break
		}
		named, ok := strings.CutPrefix(word, "--")
		if !ok {
			keep(words[i])
			continue
		}
		name, value, valued := strings.Cut(named, "=")
		switch {
		case slices.Contains(flags, name):
			if valued {
				return Given{}, Wrong(command, usage, "--"+name+" stands alone and takes no value.")
			}
			given.options[name] = append(given.options[name], "")
		case slices.Contains(values, name) || slices.Contains(lists, name):
			if !valued {
				if i+1 == len(words) || option(words[i+1].Text) {
					return Given{}, Wrong(command, usage, "--"+name+" needs a value after it.")
				}
				i++
				value = words[i].Text
			}
			given.options[name] = append(given.options[name], value)
		default:
			return Given{}, Wrong(command, usage, fmt.Sprintf("%s takes no option --%s. Put -- before words that start with -- to keep them "+
				"as words.", strings.TrimSpace("/"+command+" "+verb), strs.Typed(name)))
		}
	}
	return given, nil
}

// Whether the option was given
func (g Given) Has(name string) bool {
	return len(g.options[name]) > 0
}

// Value the option was given last, trimmed; empty when it was not given
func (g Given) Value(name string) string {
	values := g.options[name]
	if len(values) == 0 {
		return ""
	}
	return strings.TrimSpace(values[len(values)-1])
}

// Value the option was given last, trimmed; nil when it was not given
func (g Given) Pointer(name string) *string {
	if !g.Has(name) {
		return nil
	}
	value := g.Value(name)
	return &value
}

// Every value the option was given, trimmed, blank ones left out
func (g Given) All(name string) []string {
	var out []string
	for _, value := range g.options[name] {
		if value = strings.TrimSpace(value); value != "" {
			out = append(out, value)
		}
	}
	return out
}

// The one word the verb takes, a usage error saying why when it was given none or more
func (g Given) One(why string) (string, error) {
	if len(g.Words) != 1 {
		return "", g.Wrong(why)
	}
	return g.Words[0], nil
}

// The words from the one at i on as the line holds them, quotes and line breaks as typed; one word alone as it reads
func (g Given) Text(i int) string {
	switch {
	case i >= len(g.Words):
		return ""
	case i == len(g.Words)-1:
		return strings.TrimSpace(g.Words[i])
	}
	return strings.TrimSpace(g.line[g.spans[i][0]:])
}

// The words from the one at i on joined as they lay apart in the line: by the line breaks that stood between two, else by a space
func (g Given) Rest(i int) string {
	var out strings.Builder
	for j := i; j < len(g.Words); j++ {
		if j > i {
			if breaks := strings.Count(g.line[g.spans[j-1][1]:g.spans[j][0]], "\n"); breaks > 0 {
				out.WriteString(strings.Repeat("\n", breaks))
			} else {
				out.WriteString(" ")
			}
		}
		out.WriteString(g.Words[j])
	}
	return strings.TrimSpace(out.String())
}

// Usage error of the verb the words were given to, saying why they don't fit it
func (g Given) Wrong(why string) error {
	return Wrong(g.command, g.usage, why)
}

// Usage error of a verb of the command: what it takes, then why the words given don't fit it
func Wrong(command, usage, why string) error {
	return errors.New(usageMark + " /" + command + " usage: " + usage + "\n" + why)
}

// What a command answers of its words: what they said, or a usage error as the answer itself, shown as it is so a session reads what the
// command takes rather than a refusal
func Answered(said string, err error) (string, error) {
	if err != nil && strings.HasPrefix(err.Error(), usageMark) {
		return err.Error(), nil
	}
	return said, err
}
