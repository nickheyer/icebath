package slash

import (
	"context"
	"slices"
	"strings"
	"unicode"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/registry"
)

type Command struct {
	Name    string
	Aliases []string
	Usage   string
	Help    string
	Run     func(ctx context.Context, call *Call) (string, error)
	// Loads a skill or a bundle of skills, listed apart from the other commands
	Skill bool
	// Apps the command is turned off in alone, such as one of a skill turned off in the terminal app, whose lists leave it out
	Off []string
	// A command of the user's own, such as a quick command of the profile, which never takes a name or alias another command has in
	// any case, whatever order they were registered in
	Own bool
	// It steers the work of the session: stops it, takes it back, sends it again, answers what it waits on or sets more beside it. A chat
	// of several people that keeps the steering of its session to one of them has that one alone run it
	Steers bool
	// Roots of the projects whose sessions alone have the command, such as one extensions those projects keep bring: it is one of a session
	// working in one of those folders or below it, and of no other. Every session's when empty
	Folders []string
	// Values a hole of its usage takes, such as the names of the profiles for [name], read as a user completes the line (complete.go);
	// nil for a command whose holes take anything, or whose words its usage writes
	Values func(ctx context.Context, ask Ask) []Value
	// Loads a bundle of skills rather than one. And a skill shipped with icebath, with how often it was used, which the list of commands
	// ranks skills by
	Bundle  bool
	Bundled bool
	Uses    int64
	// An extension brings it rather than icebath itself
	Extra bool
}

// Whether the command is one of a session working in the folder: every command, and one of projects only in those projects
func (c Command) Of(cwd string) bool {
	if len(c.Folders) == 0 {
		return true
	}
	if cwd == "" {
		return false
	}
	resolved := fsx.Resolved(cwd)
	return slices.ContainsFunc(c.Folders, func(folder string) bool { return fsx.Within(resolved, folder) })
}

// One run of a command in a session
type Call struct {
	SessionID string
	Argument  string
	// Folder the session works in
	Cwd string
	// Surface the session is shown on, such as "tui", whose own turned off skills a skill's command leaves out
	Platform string
	// Settings of the session: those of its profile with the session's own over them
	Config *config.Config
	// The commands the user who typed it may run where they typed it, by name without the slash, where a chat app limits theirs: what
	// lists the commands lists these alone. Nil where they may run every one
	Commands []string
	// Commands the place it was typed in answers itself before the server is asked, such as the one a chat app starts a chat over with:
	// none of them is run here, and what lists the commands lists them with the server's
	Answered []Command
	// The place it was typed in shows a question of the session as choices a user picks, as a chat app does: a command typed there with
	// nothing after it asks what it takes rather than listing it
	Picks bool
}

type Registrant interface {
	// Commands of the profile of the settings, such as the quick commands it keeps and those of the plugins it installed besides the ones
	// every profile has
	Commands(cfg *config.Config) []Command
}

type Registry struct {
	registrants registry.List[Registrant]
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants.Register(registrant)
}

// Snapshot returns a registry of the registrants registered so far, which no registrant registered later joins
func (r *Registry) Snapshot() *Registry {
	out := &Registry{}
	out.registrants.Register(r.registrants.All()...)
	return out
}

// Every command of the profile of the settings, in the order they were registered, a name or alias an earlier command took never given to
// a later one. The user's own commands come after all the others, so none of them shadows one, and one that names another in any case
// is left out. Those of projects come last, so a repository's command never takes a name from one every session has
func (r *Registry) Commands(cfg *config.Config) []Command {
	var commands, own, projects []Command
	for _, registrant := range r.registrants.All() {
		for _, command := range registrant.Commands(cfg) {
			switch {
			case len(command.Folders) > 0:
				projects = append(projects, command)
			case command.Own:
				own = append(own, command)
			default:
				commands = append(commands, command)
			}
		}
	}
	var out []Command
	// The names taken so far as they are written, and in any case for the user's own commands, which a name in another case names too
	taken, takenAnyCase := map[string]bool{}, map[string]bool{}
	for _, command := range slices.Concat(commands, own, projects) {
		named := func(name string) bool { return taken[name] || command.Own && takenAnyCase[folded(name)] }
		if named(command.Name) {
			continue
		}
		command.Aliases = slices.DeleteFunc(slices.Clone(command.Aliases), named)
		for _, name := range append([]string{command.Name}, command.Aliases...) {
			taken[name], takenAnyCase[folded(name)] = true, true
		}
		out = append(out, command)
	}
	return out
}

// What two names share exactly when they are the same name in any case, as strings.EqualFold tells it: each letter by the least of the
// letters it folds to
func folded(name string) string {
	return strings.Map(func(r rune) rune {
		least := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			least = min(least, next)
		}
		return least
	}, name)
}

// Command of the profile of the settings the text starts with and the argument after its name. false when the text names none
func (r *Registry) Command(cfg *config.Config, text string) (Command, string, bool) {
	word, argument, _ := strings.Cut(strings.TrimSpace(text), " ")
	name, ok := strings.CutPrefix(word, "/")
	if !ok || name == "" {
		return Command{}, "", false
	}
	for _, command := range r.Commands(cfg) {
		if command.Name == name || slices.Contains(command.Aliases, name) {
			return command, strings.TrimSpace(argument), true
		}
	}
	return Command{}, "", false
}

type Slash struct {
	Registry
}

func New() *Slash {
	return &Slash{}
}
