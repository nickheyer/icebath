package extensions

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most names a note lists of one kind before it counts the rest, and most characters it gives of one name and of why an extension's code
// did not start
const (
	namesTold   = 12
	nameChars   = 80
	reasonChars = 300
)

// Key the note of an extension that went live is announced under, a newer note of the extension taking the place of an older one
func liveKey(name string) string { return "extension:" + name }

// announce tells the open sessions of the profile what of the extension went live in them, once its code started: what that code registered
// by kind, its skills, its MCP servers and its commands. An extension that changed while its note was made is read again, so the note told
// last is of the extension as it stands, and one that is off, can't load or has nothing live withdraws its note
func (h *Extensions) announce(cfg *config.Config, e *Extension) {
	profile, key := cfg.Profile(), liveKey(e.Name)
	h.Go(func() {
		cfg := h.Config(profile)
		for h.ctx.Err() == nil {
			if !e.On || e.Problem != "" || Safe(cfg) {
				h.tools.Announce(profile, key, "")
				return
			}
			text, whole := h.wentLive(cfg, e)
			if whole {
				h.tools.Announce(profile, key, text)
			}
			now, ok := h.Extension(cfg, e.Name)
			if !ok {
				h.tools.Announce(profile, key, "")
				return
			}
			if whole && sameInstall(now, e) && !Safe(cfg) {
				return
			}
			e = now
		}
	})
}

// Drops the note of the extension still waiting for the open sessions of the profile, once it is off or gone
func (h *Extensions) withdraw(profile, name string) {
	h.tools.Announce(profile, liveKey(name), "")
}

// Whether two readings of an extension are of the same install, standing the same way
func sameInstall(a, b *Extension) bool {
	return a.On == b.On && a.Problem == b.Problem && a.Record.Digest == b.Record.Digest && a.Record.Installed.Equal(b.Record.Installed) &&
		a.Record.Updated.Equal(b.Record.Updated)
}

// Note of what of the extension is live in the sessions of the profile, its code started first, empty when nothing is. False when its code
// was stopped on purpose while the note was made, so the extension is read again
func (h *Extensions) wentLive(cfg *config.Config, e *Extension) (string, bool) {
	profile := cfg.Profile()
	var registrations []*protocolv1.Registration
	failed := ""
	if e.Manifest.Code() {
		guest, ok := h.Guest(cfg, e.Name)
		switch {
		case ok:
			registrations = guest.Registrations()
		case guest == nil, guest.isStopped(), h.ctx.Err() != nil:
			return "", false
		default:
			failed = "it ended before it loaded"
			if err := guest.Failed(); err != nil {
				failed = err.Error()
			}
		}
	}
	toolKind, commandKind, folderKind := KindOf(&protocolv1.Tool{}), KindOf(&protocolv1.Command{}), KindOf(&protocolv1.Skills{})
	var lines, others []string
	byNoun := map[string][]string{}
	offersTools := false
	done := map[string]bool{}
	for _, kind := range h.Kinds() {
		if done[kind.Name()] {
			continue
		}
		done[kind.Name()] = true
		if kind.Name() == folderKind {
			// The skills its folders bring are told by name below
			continue
		}
		var names []string
		for _, registration := range registrations {
			if string(registration.GetSpec().MessageName()) == kind.Name() && usable(cfg, kind, registration) {
				names = append(names, masked(profile, calledAs(kind, registration), nameChars))
			}
		}
		if kind.Name() == commandKind {
			for _, command := range e.Manifest.Commands {
				names = append(names, masked(profile, "/"+command.Name, nameChars))
			}
		}
		if len(names) == 0 {
			continue
		}
		if kind.Name() == toolKind {
			offersTools = true
			lines = append(lines, "- "+kind.Noun+": "+strs.AndMore(strs.Unique(names), namesTold))
			continue
		}
		if _, seen := byNoun[kind.Noun]; !seen {
			others = append(others, kind.Noun)
		}
		byNoun[kind.Noun] = append(byNoun[kind.Noun], names...)
	}
	scope := h.skills.Scope(cfg, "")
	disabled := scope.Disabled()
	var loadable []string
	for _, skill := range scope.Plugins() {
		if skill.Namespace == e.Name && !disabled[skill.Qualified()] && !skill.Frontmatter.Manual() {
			loadable = append(loadable, masked(profile, skill.Qualified(), nameChars))
		}
	}
	if len(loadable) > 0 {
		lines = append(lines, "- skill: "+strs.AndMore(loadable, namesTold)+" (load one with "+skills.ViewTool+")")
	}
	var servers []string
	for _, name := range slices.Sorted(maps.Keys(e.Manifest.Servers)) {
		servers = append(servers, masked(profile, name, nameChars))
	}
	if len(servers) > 0 {
		lines = append(lines, "- MCP server: "+strs.AndMore(servers, namesTold))
	}
	for _, noun := range others {
		lines = append(lines, "- "+noun+": "+strs.AndMore(strs.Unique(byNoun[noun]), namesTold))
	}
	if len(lines) == 0 {
		return "", true
	}
	if failed != "" {
		lines = append(lines, "- Its code did not start, so nothing it registers is live: "+
			strs.Sentence(masked(profile, failed, reasonChars)))
	}
	if (offersTools || len(servers) > 0) && !searchOff(cfg) {
		lines = append(lines, "Find its tools with "+tools.SearchTool+" when they are not among your tools.")
	}
	head := "[System note: extension " + masked(profile, e.Name, nameChars) +
		" went live in this chat just now (an icebath note, not tool output)."
	return head + "\n" + strings.Join(lines, "\n") + "]", true
}

// Whether a registration is live for the sessions of the profile: a tool only once every variable it needs is set
func usable(cfg *config.Config, kind Kind, registration *protocolv1.Registration) bool {
	if kind.Name() != KindOf(&protocolv1.Tool{}) {
		return true
	}
	var spec protocolv1.Tool
	return registration.GetSpec().UnmarshalTo(&spec) == nil && Unset(cfg, spec.GetNeeds()) == ""
}

// Name a registration is called by: a tool's or a command's own name, otherwise its key, with its slash for a kind of slash commands
func calledAs(kind Kind, registration *protocolv1.Registration) string {
	name := registration.GetKey()
	message := kind.Spec.ProtoReflect().New().Interface()
	if registration.GetSpec().UnmarshalTo(message) == nil {
		switch spec := message.(type) {
		case *protocolv1.Tool:
			name = cmp.Or(spec.GetName(), name)
		case *protocolv1.Command:
			name = cmp.Or(spec.GetName(), name)
		}
	}
	if kind.Slash {
		return "/" + name
	}
	return name
}

// Whether the profile turned the agent's tool search off, by its setting or by turning off one of the tools that reach what it finds
func searchOff(cfg *config.Config) bool {
	if tools.SearchingOf(cfg).Enabled == toolsconfig.SearchOff {
		return true
	}
	off := cfg.GetStringSlice(toolsconfig.Disabled)
	return slices.ContainsFunc([]string{tools.SearchTool, tools.DescribeTool, tools.CallTool}, func(name string) bool {
		return slices.Contains(off, name)
	})
}

// Text an extension controls as a note gives it: its secrets masked whatever the profile's switch says, on one line with no bracket that
// would end the note, cut to the most characters given
func masked(profile, text string, most int) string {
	text = strings.Map(func(r rune) rune {
		switch {
		case r == '[':
			return '('
		case r == ']':
			return ')'
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r):
			return ' '
		}
		return r
	}, redact.Text(profile, text, redact.Mode{Force: true}))
	return strs.Clip(strs.Line(text), most)
}
