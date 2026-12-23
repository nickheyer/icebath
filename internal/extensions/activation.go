package extensions

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/config"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Activation is what an extension that just loaded does now, read from what it registered, and what waits for a later reply.
type Activation struct {
	Name string
	// Live as soon as the extension loads: slash commands, hooks, chat apps, and language packs.
	Commands, Hooks, Apps, Locales []string
	// Live in the open sessions of the profile now: skills, and the MCP servers the extension bundles.
	Skills  []string
	Servers []ServerState
	// Tools and prompt sections the open sessions pick up starting with their next reply.
	Tools, Prompts []string
	// Failed holds why the extension did not load.
	Failed string
	// Notice is the note the open sessions of the profile receive with their next reply, or empty when nothing went live.
	Notice string
	// extension is the extension's name, the only form of its identity the note carries.
	extension string
}

// ServerState is an MCP server an extension bundles, as it stands right after activation.
type ServerState struct {
	Name      string
	Connected bool
	// Tools counts the server's tools without its resource and prompt helpers.
	Tools int
	// Prefix starts the name of every tool of the server.
	Prefix string
	Error  string
}

// ServerLinker connects the MCP servers an extension bundles in the running process, so a freshly installed extension's servers are usable
// without a reload. A server that fails to connect is reported, never retried, and so is a name that another server holds in its place.
type ServerLinker interface {
	LinkServers(ctx context.Context, cfg *config.Config, extension string, names []string) []ServerState
}

// Forgetter is optionally implemented by registrants that keep something for an extension outside its folders, such as the sign-ins and
// settings of the MCP servers it bundles, and drop it when the extension is removed, so a later extension of the same name starts clean.
type Forgetter interface {
	// ForgetExtension drops what is kept for extension name, whose manifest declared the MCP servers listed in servers.
	ForgetExtension(cfg *config.Config, name string, servers []string) error
}

// Noter delivers a note to the open sessions of a profile with their next reply. The note is written for the model and the transcript, and
// never starts a reply by itself.
type Noter interface {
	// NoteOpen queues text for every open session of cfg's profile and returns how many took it.
	NoteOpen(ctx context.Context, cfg *config.Config, text string) int
}

// Activate loads extension name in cfg's profile if it is enabled, connects the MCP servers it bundles, tells the open sessions what went
// live, and returns what it does now and what waits for a later reply. It returns nil for an extension that is not installed or is off.
func (h *Extensions) Activate(ctx context.Context, cfg *config.Config, name string) *Activation {
	e, ok := h.Extension(cfg, name)
	if !ok || !e.On {
		return nil
	}
	out := &Activation{Name: e.Title(), extension: e.Name}
	if e.Problem != "" {
		out.Failed = e.Problem
		return out
	}
	if e.Manifest.Code() {
		guest, err := h.Up(cfg, name)
		if err != nil {
			out.Failed = err.Error()
			return out
		}
		out.read(guest)
	}
	out.Skills = append(out.Skills, e.Manifest.Skills...)
	slices.Sort(out.Skills)
	out.Skills = slices.Compact(out.Skills)
	if names := slices.Sorted(maps.Keys(e.Manifest.Servers)); len(names) > 0 {
		if linker, ok := capability[ServerLinker](&h.Registry); ok {
			out.Servers = linker.LinkServers(ctx, cfg, e.Name, names)
		} else {
			for _, server := range names {
				out.Servers = append(out.Servers, ServerState{Name: server, Error: "this icebath build cannot connect MCP servers"})
			}
		}
	}
	if out.Notice = out.note(); out.Notice != "" {
		if noter, ok := capability[Noter](&h.Registry); ok {
			noter.NoteOpen(ctx, cfg, out.Notice)
		}
	}
	return out
}

// read fills the live and deferred lists from what guest registered.
func (a *Activation) read(guest *Guest) {
	for _, item := range Specs[protocolv1.Command](guest) {
		a.Commands = append(a.Commands, "/"+cmp.Or(item.Spec.GetName(), item.Key))
	}
	for _, item := range Specs[protocolv1.Hook](guest) {
		if point := cmp.Or(item.Spec.GetPoint(), item.Key); !slices.Contains(a.Hooks, point) {
			a.Hooks = append(a.Hooks, point)
		}
	}
	for _, item := range Specs[protocolv1.ChatApp](guest) {
		a.Apps = append(a.Apps, item.Key)
	}
	for _, item := range Specs[protocolv1.LocalePack](guest) {
		a.Locales = append(a.Locales, item.Key)
	}
	for _, item := range Specs[protocolv1.Skills](guest) {
		a.Skills = append(a.Skills, cmp.Or(item.Spec.GetDir(), item.Key))
	}
	for _, item := range Specs[protocolv1.Tool](guest) {
		a.Tools = append(a.Tools, item.Key)
	}
	for _, item := range Specs[protocolv1.Section](guest) {
		a.Prompts = append(a.Prompts, item.Key)
	}
	for _, list := range [][]string{a.Commands, a.Hooks, a.Apps, a.Locales, a.Tools, a.Prompts} {
		slices.Sort(list)
	}
}

// noteRunes bounds each piece of extension-supplied text in the note.
const noteRunes = 160

// noted returns text as one plain line for the note: brackets and control characters become spaces, so nothing an extension or its server
// supplies can close the note early or start a line that reads as the system or the user, and it is cut to noteRunes.
func noted(text string) string {
	text = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r == '[' || r == ']' || unicode.IsControl(r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			return ' '
		}
		return r
	}, text)), " ")
	if runes := []rune(text); len(runes) > noteRunes {
		text = string(runes[:noteRunes]) + "..."
	}
	return text
}

// note renders what went live as the note open sessions receive: the skills, and for each MCP server its tool prefix and count or why it
// did not connect. Tools are not listed one by one, because the note stays in each session's history and tool search lists them on demand.
// The extension is named by its validated name rather than its free-form title, and every other piece of text it supplies is flattened by
// noted.
func (a *Activation) note() string {
	if len(a.Skills) == 0 && len(a.Servers) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("[System note from icebath, not tool output: the extension " + cmp.Or(a.extension, noted(a.Name)) +
		" was installed and is live in this session now.")
	for _, skill := range a.Skills {
		b.WriteString("\n- Skills from " + noted(skill) + ": load one with the skill tool.")
	}
	connected := false
	for _, server := range a.Servers {
		if server.Connected {
			connected = true
			fmt.Fprintf(&b, "\n- MCP server %s: %d tools named %s*.", noted(server.Name), server.Tools, noted(server.Prefix))
			continue
		}
		fmt.Fprintf(&b, "\n- MCP server %s: not connected (%s).", noted(server.Name), cmp.Or(noted(server.Error), "unknown error"))
	}
	if connected {
		b.WriteString("\nIts MCP tools are found with tool search.")
	}
	var later []string
	if len(a.Tools) > 0 {
		later = append(later, fmt.Sprintf("%d tools", len(a.Tools)))
	}
	if len(a.Prompts) > 0 {
		later = append(later, fmt.Sprintf("%d prompt sections", len(a.Prompts)))
	}
	if len(later) > 0 {
		b.WriteString("\nStarting with the next reply: " + strings.Join(later, " and ") + ".")
	}
	b.WriteString("]")
	return b.String()
}
