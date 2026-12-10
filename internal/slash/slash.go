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

// Command parses a leading slash command and its trailing argument from text, returning false if unmatched.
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
