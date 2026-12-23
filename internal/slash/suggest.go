package slash

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/slashmatch"
)

// Where a suggestion comes from.
const (
	// SuggestCommand completes the name of a command or skill.
	SuggestCommand = "command"
	// SuggestArgument completes a word the command takes.
	SuggestArgument = "argument"
	// SuggestHistory repeats an earlier message that starts with the line.
	SuggestHistory = "history"
)

// Recaller supplies the messages a person sent earlier, so a line that is no command can be completed from them.
type Recaller interface {
	// Recall returns the earlier messages of the session, newest first, or nil when it has none.
	Recall(ctx context.Context, cfg *config.Config, session string) []string
}

// Suggestion is the single best continuation of a typed line. Suffix is the text to append, empty when there is none.
type Suggestion struct {
	Suffix, Source string
}

// Suggest returns the single best continuation of a typed line: the rest of the shortest command name that starts with what is typed,
// the rest of the next word the command takes that the caller may send, the rest of the next stacked skill, or the rest of an earlier
// message that starts with the line.
func (r *Registry) Suggest(ctx context.Context, cfg *config.Config, line string, where Where) Suggestion {
	typed, ok := strings.CutPrefix(line, "/")
	if !ok || strings.Contains(typed, "\n") {
		return r.recalled(ctx, cfg, line, where)
	}
	commands := r.visible(cfg, where)
	name, argument, spaced := Split(typed)
	if !spaced {
		return Suggestion{Suffix: shortest(commands, name), Source: SuggestCommand}.filled()
	}
	at := Find(commands, name)
	var command Command
	switch {
	case where.Usage != "":
		command = Command{Name: name, Usage: where.Usage}
	case at >= 0:
		command = commands[at]
	default:
		return r.recalled(ctx, cfg, line, where)
	}
	done, typing := slashmatch.Words(argument)
	if command.Skill {
		for _, offer := range stacked(commands, command, done, typing) {
			if rest, ok := strings.CutPrefix(strings.TrimSpace(offer.Text), typing); ok && rest != "" {
				return Suggestion{Suffix: rest, Source: SuggestCommand}
			}
		}
		return r.recalled(ctx, cfg, line, where)
	}
	for _, slot := range slashmatch.Next(command.Usage, done) {
		if rest, ok := continues(slot.Word, typing); ok && !command.keeps(where.caller(), done, slot.Word) {
			return Suggestion{Suffix: rest, Source: SuggestArgument}
		}
	}
	return r.recalled(ctx, cfg, line, where)
}

// filled clears the source of a suggestion that has nothing to append.
func (s Suggestion) filled() Suggestion {
	if s.Suffix == "" {
		return Suggestion{}
	}
	return s
}

// continues returns what word adds to typed when word starts with it in any letter case and is longer.
func continues(word, typed string) (string, bool) {
	if word == "" || len(word) <= len(typed) || !strings.EqualFold(word[:len(typed)], typed) {
		return "", false
	}
	return word[len(typed):], true
}

// shortest returns what the shortest command name or alias that starts with typed adds to it, so "/he" suggests "lp" before any
// longer name.
func shortest(commands []Command, typed string) string {
	var names []string
	for _, command := range commands {
		for _, name := range append([]string{command.Name}, command.Aliases...) {
			if _, ok := continues(name, typed); ok {
				names = append(names, name)
			}
		}
	}
	if len(names) == 0 {
		return ""
	}
	slices.SortStableFunc(names, func(a, b string) int { return cmp.Compare(len(a), len(b)) })
	return names[0][len(typed):]
}

// recalled completes the last line of line from the newest earlier message that has a line starting with it.
func (r *Registry) recalled(ctx context.Context, cfg *config.Config, line string, where Where) Suggestion {
	text := line
	if at := strings.LastIndex(line, "\n"); at >= 0 {
		text = line[at+1:]
	}
	if strings.TrimSpace(text) == "" || where.Session == "" {
		return Suggestion{}
	}
	for _, recaller := range r.recallers() {
		for _, message := range recaller.Recall(ctx, cfg, where.Session) {
			lines := strings.Split(message, "\n")
			for _, earlier := range slices.Backward(lines) {
				earlier = strings.TrimRight(earlier, "\r")
				if rest, ok := strings.CutPrefix(earlier, text); ok && rest != "" {
					return Suggestion{Suffix: rest, Source: SuggestHistory}
				}
			}
		}
	}
	return Suggestion{}
}

// recallers collects every Recaller across this registry and any nested registries.
func (r *Registry) recallers() []Recaller {
	var out []Recaller
	for _, item := range r.registrants.All() {
		if nested, ok := inner(item).(*Registry); ok {
			out = append(out, nested.recallers()...)
		} else if recaller, ok := inner(item).(Recaller); ok {
			out = append(out, recaller)
		}
	}
	return out
}
