package slash

import (
	"cmp"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/slashmatch"
)

// What a command does when it is sent while a reply runs.
const (
	// BusyRun runs the command at once, beside the reply.
	BusyRun = "run"
	// BusyIdle refuses the command until the reply is done.
	BusyIdle = "idle"
	// BusyStop stops the reply first, then runs the command.
	BusyStop = "stop"
)

// Form is a way of calling a command that a chat app permits under its own name, apart from the rest of the command. A sender who
// may run the command still needs the form's name to use the form, and a sender granted only the form can use nothing else of the
// command.
type Form struct {
	// Key names the form in command permissions. It is the name of another command that does the same, such as "subgoal" for the
	// /goal forms that manage the goal's criteria, so one name permits the same thing however it is called.
	Key string
	// Lead holds the words the argument starts with to select the form. Flag is an option that selects it wherever it stands
	// before a bare "--". One of the two is set.
	Lead, Flag string
	// Usage is the alternative of the command's usage that the form covers, written exactly as it stands there.
	Usage string
	// Help says what the form does.
	Help string
}

// ArgumentMode returns what the command takes after its name: the declared Mode, or what its usage describes.
func (c Command) ArgumentMode() string {
	return cmp.Or(c.Mode, slashmatch.Mode(c.Usage))
}

// Policy returns what the command does when it is sent while a reply runs.
func (c Command) Policy() string {
	return cmp.Or(c.Busy, BusyRun)
}

// Form returns the form that argument selects, or false when it calls the plain command.
func (c Command) Form(argument string) (Form, bool) {
	if len(c.Forms) == 0 {
		return Form{}, false
	}
	words := strings.Fields(strings.ToLower(argument))
	// Words after a bare "--" are text for the command, never options.
	options := words
	if at := slices.Index(words, "--"); at >= 0 {
		options = words[:at]
	}
	for _, form := range c.Forms {
		if form.Flag != "" && slices.Contains(options, strings.ToLower(form.Flag)) {
			return form, true
		}
		lead := strings.Fields(strings.ToLower(form.Lead))
		if len(lead) > 0 && len(words) >= len(lead) && slices.Equal(words[:len(lead)], lead) {
			return form, true
		}
	}
	return Form{}, false
}

// Key returns the name that command permissions know this call by: the key of the form argument selects, or the command's name.
func (c Command) Key(argument string) string {
	if form, ok := c.Form(argument); ok {
		return form.Key
	}
	return c.Name
}

// named reports whether allowed lists the command by its name or one of its aliases.
func (c Command) named(allowed []string) bool {
	return slices.ContainsFunc(append([]string{c.Name}, c.Aliases...), func(name string) bool {
		return slices.Contains(allowed, strings.ToLower(name))
	})
}

// Permitted reports whether a sender limited to the allowed names may make this call. A nil list allows every call. A form needs
// its own key, and the rest of the command needs the command's name or an alias.
func (c Command) Permitted(argument string, allowed []string) bool {
	if allowed == nil {
		return true
	}
	if form, ok := c.Form(argument); ok {
		return slices.Contains(allowed, strings.ToLower(form.Key))
	}
	return c.named(allowed)
}

// Granted returns the usage and the forms a sender limited to the allowed names can use, and false when the sender can use nothing
// of the command. A nil list grants everything. The usage leaves out the forms the sender has no key for, and for a sender who
// holds only forms it lists those forms alone.
func (c Command) Granted(allowed []string) (string, []Form, bool) {
	if allowed == nil {
		return c.Usage, c.Forms, true
	}
	var held []Form
	usage := c.Usage
	for _, form := range c.Forms {
		if slices.Contains(allowed, strings.ToLower(form.Key)) {
			held = append(held, form)
			continue
		}
		usage = without(usage, form.Usage)
	}
	if c.named(allowed) {
		return usage, held, true
	}
	if len(held) == 0 {
		return "", nil, false
	}
	shown := make([]string, len(held))
	for i, form := range held {
		shown[i] = form.Usage
	}
	return strings.Join(shown, " | "), held, true
}

// without removes one alternative from usage, together with the bar that separated it from its neighbour.
func without(usage, alternative string) string {
	at := strings.Index(usage, alternative)
	if alternative == "" || at < 0 {
		return usage
	}
	before, after := usage[:at], usage[at+len(alternative):]
	if rest, ok := strings.CutPrefix(strings.TrimLeft(after, " "), "|"); ok {
		return before + strings.TrimLeft(rest, " ")
	}
	if rest, ok := strings.CutSuffix(strings.TrimRight(before, " "), "|"); ok {
		return strings.TrimRight(rest, " ") + after
	}
	return strings.TrimSpace(strings.TrimRight(before, " ") + " " + strings.TrimLeft(after, " "))
}

// May reports whether the caller may use the permission name key. A caller without a list of allowed names may use every name.
func (c *Call) May(key string) bool {
	return c.Commands == nil || slices.Contains(c.Commands, strings.ToLower(key))
}

// Key resolves the command that text calls and the name command permissions know the call by, which is the key of a form when the
// argument selects one. It returns false when text calls no registered command.
func (r *Registry) Key(cfg *config.Config, text string) (Command, string, bool) {
	command, argument, ok := r.Command(cfg, text)
	if !ok {
		return Command{}, "", false
	}
	return command, command.Key(argument), true
}
