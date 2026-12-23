package tools

import (
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Absentee is implemented by registrants whose tools and toolsets are listed only while they run, such as the MCP servers and the
// extensions of a profile, so a name no listed tool or toolset has may still be one of theirs.
type Absentee interface {
	// Absent reports whether name may be a tool, or with sets also a toolset, of one of them that is configured or installed for cfg's
	// profile but does not list it now, such as a server that is not connected, an extension that is stopped, or one of either that runs
	// and lists something else now than it listed before.
	Absent(cfg *config.Config, name string, sets bool) bool
	// Asleep returns the toolsets of those of them that are configured or installed for cfg's profile and may list tools they do not list
	// now, and reports whether one of them registers toolsets that cannot be named before it runs, as the code of an extension that has
	// not run since it was installed or updated does. A place that takes in every loose toolset gains such toolsets once they list them.
	Asleep(cfg *config.Config) (sets []string, unnamed bool)
}

// PlaceAbsentee is implemented by Absentee registrants whose registrants also bring places of their own once they run, such as the chat
// apps of extensions, so a place name no place lists now may still be one of theirs.
type PlaceAbsentee interface {
	// PlaceAbsent reports whether name may be the place of something configured or installed for cfg's profile that does not bring it
	// now; a blank name is no place.
	PlaceAbsent(cfg *config.Config, name string) bool
}

// placeAway reports whether the place name, which no place lists now, may be the place of a chat app that something away registers once
// it runs (PlaceAbsentee), so the settings check keeps the entry of that place: removing it would turn on there, once it runs, every tool
// the entry turns off.
func (t *Tools) placeAway(values *config.Config, name string) bool {
	return values != nil && t.root().placeAbsent(values, name)
}

// placeAbsent asks the PlaceAbsentee registrants, nested registries included, whether name may be the place of one of theirs.
func (r *Registry) placeAbsent(cfg *config.Config, name string) bool {
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			if nested.placeAbsent(cfg, name) {
				return true
			}
			continue
		}
		if absentee, ok := registrant.(PlaceAbsentee); ok && absentee.PlaceAbsent(cfg, name) {
			return true
		}
	}
	return false
}

// Absent reports whether name, which no listed tool (or with sets, toolset) has, may belong to an MCP server or an extension of cfg's
// profile that is configured or installed but not listing it now. Such a name is kept and reported, never taken away or replaced
// unattended, since that would turn the tool on, turn on more tools, or take tools away from a place once its server or extension runs;
// any other unknown name is a mistake that names nothing. The disabled tools list names tools only, so it asks without sets.
func (t *Tools) Absent(cfg *config.Config, name string, sets bool) bool {
	return t.root().absent(cfg, name, sets)
}

// absent asks the Absentee registrants, nested registries included, whether name may be one of theirs.
func (r *Registry) absent(cfg *config.Config, name string, sets bool) bool {
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			if nested.absent(cfg, name, sets) {
				return true
			}
			continue
		}
		if absentee, ok := registrant.(Absentee); ok && absentee.Absent(cfg, name, sets) {
			return true
		}
	}
	return false
}

// asleep gathers what the Absentee registrants, nested registries included, say of what is away: the toolsets they name, and whether
// one may list toolsets that cannot be named.
func (r *Registry) asleep(cfg *config.Config) (sets []string, unnamed bool) {
	for _, registrant := range r.registrants {
		var named []string
		var blind bool
		switch held := registrant.(type) {
		case *Registry:
			named, blind = held.asleep(cfg)
		case Absentee:
			named, blind = held.Asleep(cfg)
		default:
			continue
		}
		unnamed = unnamed || blind
		for _, name := range named {
			if !slices.Contains(sets, name) {
				sets = append(sets, name)
			}
		}
	}
	return sets, unnamed
}

// absence answers what is away for one check that asks about many names at once, remembering each answer: absent reports a name that
// may be a tool or toolset of something away (Absent with sets), and asleep reports, asked once, what Registry.asleep reports.
type absence struct {
	tools *Tools
	cfg   *config.Config
	known map[string]bool
	asked bool
	sets  []string
	blind bool
}

// absence returns the absence of cfg's profile.
func (t *Tools) absence(cfg *config.Config) *absence {
	return &absence{tools: t, cfg: cfg, known: map[string]bool{}}
}

// absent reports whether name may be a tool or toolset of an MCP server or an extension that is away.
func (a *absence) absent(name string) bool {
	answer, asked := a.known[name]
	if !asked {
		answer = a.tools.Absent(a.cfg, name, true)
		a.known[name] = answer
	}
	return answer
}

// asleep returns the toolsets of what is away, and whether something away may list toolsets that cannot be named.
func (a *absence) asleep() ([]string, bool) {
	if !a.asked {
		a.sets, a.blind = a.tools.root().asleep(a.cfg)
		a.asked = true
	}
	return a.sets, a.blind
}
