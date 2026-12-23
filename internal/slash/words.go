package slash

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// usageMark prefixes usage errors returned by Answered as user-visible replies rather than hard errors.
const usageMark = "⚠"

// Helping reports whether word is a help flag or keyword.
func Helping(word string) bool {
	switch strings.ToLower(word) {
	case "help", "-h", "--help", "?":
		return true
	}
	return false
}

// Asked reports whether words request help (-h or --help before -- or any raw-text boundary).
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

// Options defines space-separated --flag, single-value, and repeatable-list option names for a subcommand.
type Options struct {
	Flags, Values, Lists string
	// Number of leading positional words before the remainder of the line is treated as raw text (0 disables).
	Raw int
}

// Given stores parsed positional words, option values, and original line spans for a subcommand.
type Given struct {
	Words   []string
	options map[string][]string
	// Original input line and [start, end) byte spans for each positional word.
	line  string
	spans [][2]int
	// Command name and usage string for formatting error messages.
	command, usage string
}

// Parse extracts positional words and options from words according to takes, returning a usage error on invalid flags or missing values.
func Parse(command, verb, usage string, takes Options, line string, words []strs.Word) (Given, error) {
	flags, values, lists := strings.Fields(takes.Flags), strings.Fields(takes.Values), strings.Fields(takes.Lists)
	// Check whether word is a known option so it is not consumed as the preceding option's value.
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
				return Given{}, Wrong(command, usage, "--"+name+" does not accept a value.")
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
			return Given{}, Wrong(command, usage, fmt.Sprintf("%s has no option --%s. Use -- before arguments starting with --.",
				strings.TrimSpace("/"+command+" "+verb), strs.Typed(name)))
		}
	}
	return given, nil
}

// Has reports whether the named option was provided.
func (g Given) Has(name string) bool {
	return len(g.options[name]) > 0
}

// Value returns the last trimmed value for the named option, or empty if omitted.
func (g Given) Value(name string) string {
	values := g.options[name]
	if len(values) == 0 {
		return ""
	}
	return strings.TrimSpace(values[len(values)-1])
}

// Pointer returns a pointer to the last trimmed value for the named option, or nil if omitted.
func (g Given) Pointer(name string) *string {
	if !g.Has(name) {
		return nil
	}
	value := g.Value(name)
	return &value
}

// All returns all non-empty trimmed values for the named option.
func (g Given) All(name string) []string {
	var out []string
	for _, value := range g.options[name] {
		if value = strings.TrimSpace(value); value != "" {
			out = append(out, value)
		}
	}
	return out
}

// One returns the single positional word, or a usage error using why when zero or multiple words were provided.
func (g Given) One(why string) (string, error) {
	if len(g.Words) != 1 {
		return "", g.Wrong(why)
	}
	return g.Words[0], nil
}

// Text returns the unparsed remainder of the input line starting at word i, preserving quotes and line breaks.
func (g Given) Text(i int) string {
	switch {
	case i >= len(g.Words):
		return ""
	case i == len(g.Words)-1:
		return strings.TrimSpace(g.Words[i])
	}
	return strings.TrimSpace(g.line[g.spans[i][0]:])
}

// Rest joins positional words from index i onward, preserving line breaks between words.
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

// Wrong returns a formatted usage error using why.
func (g Given) Wrong(why string) error {
	return Wrong(g.command, g.usage, why)
}

// Wrong formats a usage error showing command, usage, and reason.
func Wrong(command, usage, why string) error {
	return errors.New(usageMark + " /" + command + " usage: " + usage + "\n" + why)
}

// Answered converts usage errors prefixed with usageMark into normal command replies.
func Answered(said string, err error) (string, error) {
	if err != nil && strings.HasPrefix(err.Error(), usageMark) {
		return err.Error(), nil
	}
	return said, err
}
