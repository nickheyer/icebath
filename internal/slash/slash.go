package slash

import (
	"context"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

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
	// Skill indicates whether the command loads a skill or skill bundle.
	Skill bool
	// Off lists platforms where this command is disabled.
	Off []string
	// Own marks user-defined commands (such as quick commands), which never shadow built-in commands in any case.
	Own bool
	// Steers indicates whether the command controls active session execution (stop, retry, answer, queue),
	// allowing multi-user chats to restrict it to one owner.
	Steers bool
	// Folders restricts the command to sessions working inside these project roots; empty applies to all sessions.
	Folders []string
	// Values supplies completion candidates for usage placeholders (complete.go), or nil for free-form/keyword arguments.
	Values func(ctx context.Context, ask Ask) []Value
	// Bundle, Bundled, and Uses describe skill bundle status, built-in origin, and invocation count for ranking.
	Bundle  bool
	Bundled bool
	Uses    int64
	// Extra indicates the command is provided by an extension rather than built into icebath.
	Extra bool
	// Mode says what the command takes after its name (slashmatch.ModeOptions, ModeText or ModeMixed); empty reads it from Usage.
	Mode string
	// Busy says what happens when the command is sent while a reply runs (BusyRun, BusyIdle or BusyStop); empty is BusyRun.
	Busy string
	// Gate names a boolean setting that turns the command on; empty leaves it on. While the setting is off the command is not
	// listed, completed or run.
	Gate string
	// Forms lists the ways of calling the command that a chat app permits under their own names (forms.go).
	Forms []Form
}

// Reports whether the command applies to sessions in cwd.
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

// Call stores the context and arguments for a single slash command invocation.
type Call struct {
	SessionID string
	Argument  string
	// Working directory for the session.
	Cwd string
	// Client surface identifier used to filter surface-disabled skills.
	Platform string
	// Effective configuration for the session (profile settings with session overrides).
	Config *config.Config
	// Allowed command names (without slash) when the caller's chat app restricts permissions; nil allows all commands.
	Commands []string
	// Commands handled directly by the client surface (merged into command listings without running on the server).
	Answered []Command
	// Picks indicates that the client displays interactive choice prompts instead of plain-text usage for bare commands.
	Picks bool
}

type Registrant interface {
	// Commands returns slash commands enabled for cfg (such as quick commands and plugin commands).
	Commands(cfg *config.Config) []Command
}

type Registry struct {
	registrants registry.List[Registrant]
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants.Register(registrant)
}

// Snapshot returns a point-in-time copy of the registry unaffected by subsequent registrations.
func (r *Registry) Snapshot() *Registry {
	out := &Registry{}
	out.registrants.Register(r.registrants.All()...)
	return out
}

// Commands resolves all registered commands for cfg, deduplicating names and aliases
// (built-in commands first, user-defined case-insensitively next, project commands last).
func (r *Registry) Commands(cfg *config.Config) []Command {
	var commands, own, projects []Command
	for _, registrant := range r.registrants.All() {
		for _, command := range registrant.Commands(cfg) {
			switch {
			case command.Gate != "" && !cfg.GetBool(command.Gate):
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
	// Track claimed names strictly, and fold case for user-defined commands.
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

// folded normalizes name for case-insensitive comparison matching strings.EqualFold.
func folded(name string) string {
	return strings.Map(func(r rune) rune {
		least := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			least = min(least, next)
		}
		return least
	}, name)
}

// Split cuts text at its first whitespace character of any kind (space, tab, newline) into the command word and the rest, and
// reports whether text had any whitespace to cut at. Only that one character is dropped and neither part is trimmed, so
// "/plan\nbuild a parser" gives "/plan" and "build a parser".
func Split(text string) (word, rest string, spaced bool) {
	at := strings.IndexFunc(text, unicode.IsSpace)
	if at < 0 {
		return text, "", false
	}
	_, size := utf8.DecodeRuneInString(text[at:])
	return text[:at], text[at+size:], true
}

// Command parses a leading slash command and its trailing argument from text, returning false if unmatched. The command word ends
// at the first whitespace of any kind, so a command followed by a line break and its text still dispatches.
func (r *Registry) Command(cfg *config.Config, text string) (Command, string, bool) {
	word, argument, _ := Split(strings.TrimSpace(text))
	name, ok := strings.CutPrefix(word, "/")
	if !ok || name == "" {
		return Command{}, "", false
	}
	commands := r.Commands(cfg)
	if at := Find(commands, name); at >= 0 {
		return commands[at], strings.TrimSpace(argument), true
	}
	return Command{}, "", false
}

// Find returns the index of the command that the typed name calls, or -1. The name as written wins; then the same name in other
// letter case; then a name spelled with "_" for "-", the way a chat app that cannot send "-" writes it, where the command whose own
// spelling has the hyphens wins.
func Find(commands []Command, name string) int {
	names := func(c Command) []string { return append([]string{c.Name}, c.Aliases...) }
	if at := slices.IndexFunc(commands, func(c Command) bool { return slices.Contains(names(c), name) }); at >= 0 {
		return at
	}
	if at := slices.IndexFunc(commands, func(c Command) bool {
		return slices.ContainsFunc(names(c), func(n string) bool { return strings.EqualFold(n, name) })
	}); at >= 0 {
		return at
	}
	hyphened := strings.ReplaceAll(strings.ToLower(name), "_", "-")
	if at := slices.IndexFunc(commands, func(c Command) bool {
		return slices.ContainsFunc(names(c), func(n string) bool { return strings.ToLower(n) == hyphened })
	}); at >= 0 {
		return at
	}
	return slices.IndexFunc(commands, func(c Command) bool {
		return slices.ContainsFunc(names(c), func(n string) bool { return strings.ReplaceAll(strings.ToLower(n), "_", "-") == hyphened })
	})
}

type Slash struct {
	Registry
}

func New() *Slash {
	return &Slash{}
}
