package slash

import (
	"context"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/registry"
)

// Command is one slash command: how it is called, what it says of itself, who may run it, and the work it does on the server.
type Command struct {
	// Name is what the command is called by, without the slash, and Aliases are its other names.
	Name    string
	Aliases []string
	// Usage is what the command takes after its name, in the grammar pkg/slashmatch reads: words, "<placeholder>", "[optional part]",
	// "a|b" choices and "..." repeats. Completion, the listing's verbs and whether the command needs an argument are read from it.
	Usage string
	// Help says what the command does, in a short phrase.
	Help string
	// Run is the work the command does on the server, answering with the text the caller is shown.
	Run func(ctx context.Context, call *Call) (string, error)
	// Skill indicates whether the command loads a skill or skill bundle.
	Skill bool
	// Off lists platforms where this command is disabled.
	Off []string
	// Own marks user-defined commands (such as quick commands), which never shadow built-in commands in any case.
	Own bool
	// Steers indicates whether the command controls active session execution (stop, retry, answer, queue),
	// allowing multi-user chats to restrict it to one owner.
	Steers bool
	// Folders restricts the command to sessions working inside these project roots. Empty applies to every session.
	Folders []string
	// Values supplies completion candidates for usage placeholders (complete.go), or nil for free-form/keyword arguments.
	Values func(ctx context.Context, ask Ask) []Value
	// Bundle, Bundled, and Uses describe skill bundle status, built-in origin, and invocation count for ranking.
	Bundle  bool
	Bundled bool
	Uses    int64
	// Extra indicates the command is provided by an extension rather than built into icebath.
	Extra bool
	// Mode says what the command takes after its name (slashmatch.ModeOptions, ModeText or ModeMixed). Empty reads it from Usage.
	Mode string
	// Busy says what happens when the command is sent while a reply runs (BusyRun, BusyIdle or BusyStop). Empty is BusyRun.
	Busy string
	// Gate names a boolean setting that turns the command on. Empty leaves it on. While the setting is off the command is not listed,
	// completed or run.
	Gate string
	// ChatGate names a boolean setting that turns the command on for chat platforms, where it acts on the chat it was sent from. The
	// command stays on in icebath's own clients, and is not offered on a surface with no chat thread, such as a code editor (Refusal).
	ChatGate string
	// Forms lists the ways of calling the command that a chat app permits under their own names (forms.go).
	Forms []Form
	// LocalOnly keeps the command to icebath's own clients. A chat platform or another source neither lists nor runs it.
	LocalOnly bool
	// Sessionless marks a command that runs with a profile and a folder alone, before any session exists.
	Sessionless bool
	// ReadOnly marks a command that changes nothing in the session, so a viewer who does not hold the session may run it.
	ReadOnly bool
	// Needs lists the client features the caller's client must have declared for the command to be offered to it (surface.go).
	Needs []string
	// Who keeps the command, or some of its verbs, to the callers that may run it (callers.go). A command with no rule that names
	// kinds of caller admits every caller but a process the agent started.
	Who []Who
	// UiAction is what the bare command asks the caller's client to show or do, beside the text its Run answers with. A listing
	// carries it. Every command runs on the server: one with no Run of its own would only ask a client to act, which makes it the
	// client's own command, so the registry leaves it out (Registry.Dropped).
	UiAction *UiAction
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
	// Surface the command was sent from, such as "tui" or the name of a chat platform.
	Platform string
	// Client is what the caller's client declared about itself. Its Surface is Platform when left empty (Caller).
	Client surface.Client
	// Effective configuration for the session (profile settings with session overrides).
	Config *config.Config
	// Commands are the command names, without the slash, the caller's chat app allows the sender. Nil allows every command.
	Commands []string
	// Answered are the commands the gateway of the sender's chat app answers itself, such as /whoami, which /help lists beside the
	// registered ones.
	Answered []Command
	// UiAction is what this call asks the caller's client to show or do, set by Open. It goes to the caller alone.
	UiAction *UiAction
}

// Caller returns the client the call came from, on the surface the call names.
func (c *Call) Caller() surface.Client {
	client := c.Client
	if client.Surface == "" {
		client.Surface = c.Platform
	}
	return client
}

// Registrant is a feature that registers slash commands.
type Registrant interface {
	// Commands returns slash commands enabled for cfg (such as quick commands and plugin commands).
	Commands(cfg *config.Config) []Command
}

// Registry holds every registered slash command and resolves which command each name calls.
type Registry struct {
	registrants registry.List[Registrant]
	// told holds what this registry already logged it left out (tell).
	told sync.Map
}

// Register adds registrant, recording the function that called Register as the owner of its commands, which every drop of one of
// them names (Dropped).
func (r *Registry) Register(registrant Registrant) {
	r.registrants.Register(registered{Registrant: registrant, owner: registrar()})
}

// Snapshot returns a point-in-time copy of the registry unaffected by subsequent registrations.
func (r *Registry) Snapshot() *Registry {
	out := &Registry{}
	out.registrants.Register(r.registrants.All()...)
	return out
}

// Commands resolves the registered commands for cfg, each name and alias held by one command (resolve): icebath's own commands first,
// then skills, extension commands, the profile's own commands with letter case folded, and project commands last. What it leaves out is
// logged once (Dropped says it all). Each command it returns asks for its UiAction as it runs (acting) and refuses a caller its rules
// keep from it (guarded).
func (r *Registry) Commands(cfg *config.Config) []Command {
	commands, drops := r.resolve(cfg, true)
	for _, drop := range drops {
		r.tell(drop)
	}
	for i, command := range commands {
		command.UiAction = command.UiAction.Clone()
		if command.UiAction != nil {
			command = command.acting()
		}
		commands[i] = command.guarded()
	}
	return commands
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

// Find returns the index of the command that the typed name calls, or -1. The name as written wins, then the same name in other
// letter case, then a name spelled with "_" for "-", the way a chat app that cannot send "-" writes it, where the command whose own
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

// Slash is the host of the slash commands of a server.
type Slash struct {
	Registry
}

// New returns a host with no command registered.
func New() *Slash {
	return &Slash{}
}

// Commands is a fixed list of commands a feature registers as they are.
type Commands []Command

// Commands returns the list itself, whatever cfg is.
func (c Commands) Commands(*config.Config) []Command {
	return c
}
