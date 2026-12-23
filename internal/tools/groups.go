package tools

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Standing summarizes the availability and enablement state of a tool group for a profile.
type Standing struct {
	Group Group
	// Tools in display order.
	Tools []Def
	// Total tools in the group and how many are enabled.
	Total, On int
	// Enabled tools that cannot currently run, with reasons.
	Blocked []Blocked
	// Status label: "On", "Off", or "<on> of <total> on".
	State string
	// Blocked tool summary (e.g., "1 can't run"), or empty if none are blocked.
	Note string
}

// Blocked pairs an enabled tool with the user-facing reason it cannot run.
type Blocked struct {
	Tool Def
	Why  string
}

// Tools.Of returns the tool definitions eligible for the profile in cfg (global tools plus profile-scoped tools).
func (t *Tools) Of(cfg *config.Config) []Def {
	profile := cfg.Profile()
	return slices.DeleteFunc(t.Tools(), func(def Def) bool { return def.Profile != "" && def.Profile != profile })
}

// Lacking returns a user-facing reason why def cannot run in env, or "" if it is ready.
func Lacking(def Def, env *Env) string {
	switch {
	case def.Schema == nil || def.Handler == nil:
		return "Not supported in this icebath build."
	case def.Check == nil || def.Check(env):
		return ""
	case def.Lacks != nil:
		if why := strs.Sentence(def.Lacks(env)); why != "" {
			return why
		}
	}
	return "Missing required configuration or dependencies."
}

// Standings computes group availability standings for the profile in cfg, ordered by declared group order then title.
func (t *Tools) Standings(cfg *config.Config) []Standing {
	defs := t.Of(cfg)
	off := disabledSet(cfg)
	env := (&Env{Config: cfg}).Fresh()
	lacks := make([]string, len(defs))
	each(len(defs), func(i int) {
		if !off[defs[i].Name] {
			lacks[i] = Lacking(defs[i], env)
		}
	})
	heldBack(defs, off, lacks)
	return t.standings(cfg, defs, off, lacks)
}

// Listing returns group standings for the active profile alongside all registered tools and their readiness reasons.
// Checks run concurrently once per tool across both views, including code-execution withholding.
func (t *Tools) Listing(cfg *config.Config) (standings []Standing, defs []Def, lacks []string) {
	defs = t.Tools()
	env := (&Env{Config: cfg}).Fresh()
	lacks = make([]string, len(defs))
	each(len(defs), func(i int) { lacks[i] = Lacking(defs[i], env) })
	profile, off := cfg.Profile(), disabledSet(cfg)
	var own []Def
	var ownLacks []string
	var at []int
	for i, def := range defs {
		if def.Profile == "" || def.Profile == profile {
			own, ownLacks, at = append(own, def), append(ownLacks, lacks[i]), append(at, i)
		}
	}
	heldBack(own, off, ownLacks)
	for j, i := range at {
		lacks[i] = ownLacks[j]
	}
	return t.standings(cfg, own, off, ownLacks), defs, lacks
}

// disabledSet returns the set of tool names disabled for cfg's profile.
func disabledSet(cfg *config.Config) map[string]bool {
	off := map[string]bool{}
	for _, name := range cfg.GetStringSlice(toolsconfig.Disabled) {
		off[name] = true
	}
	return off
}

// declared returns a lookup function for declared Group metadata matching title for cfg's profile.
func (t *Tools) declared(cfg *config.Config) func(title string) Group {
	declared, profile := t.Groups(), cfg.Profile()
	return func(title string) Group {
		var fallback *Group
		for i := range declared {
			group := &declared[i]
			if group.Title != title {
				continue
			}
			if group.Profile == profile {
				return *group
			}
			if group.Profile == "" && fallback == nil {
				fallback = group
			}
		}
		if fallback != nil {
			return *fallback
		}
		return Group{Title: title}
	}
}

// standings aggregates defs into sorted Standing entries using precomputed disabled and lacking states.
func (t *Tools) standings(cfg *config.Config, defs []Def, off map[string]bool, lacks []string) []Standing {
	titles := Groups(defs)
	find := t.declared(cfg)
	var standings []Standing
	at := map[string]int{}
	for i, def := range defs {
		title := titles[def.Toolset]
		slot, ok := at[title]
		if !ok {
			standings = append(standings, Standing{Group: find(title)})
			slot = len(standings) - 1
			at[title] = slot
		}
		s := &standings[slot]
		s.Tools = append(s.Tools, def)
		s.Total++
		if off[def.Name] {
			continue
		}
		s.On++
		if why := lacks[i]; why != "" {
			s.Blocked = append(s.Blocked, Blocked{Tool: def, Why: why})
		}
	}
	for i := range standings {
		s := &standings[i]
		labelled := make([]labelledDef, len(s.Tools))
		for j, def := range s.Tools {
			labelled[j] = labelledDef{def: def, label: strings.ToLower(def.Label())}
		}
		slices.SortFunc(labelled, func(a, b labelledDef) int { return cmp.Compare(a.label, b.label) })
		for j, l := range labelled {
			s.Tools[j] = l.def
		}
		switch {
		case s.On == s.Total:
			s.State = "On"
		case s.On == 0:
			s.State = "Off"
		default:
			s.State = fmt.Sprintf("%d of %d on", s.On, s.Total)
		}
		if n := len(s.Blocked); n > 0 {
			s.Note = fmt.Sprintf("%d can't run", n)
		}
	}
	slices.SortStableFunc(standings, func(a, b Standing) int {
		return cmp.Or(cmp.Compare(place(a.Group), place(b.Group)), cmp.Compare(strings.ToLower(a.Group.Title), strings.ToLower(b.Group.Title)))
	})
	return standings
}

// labelledDef pairs a tool definition with its lowercased label for sorting.
type labelledDef struct {
	def   Def
	label string
}

// place returns the sort key for group, placing unordered groups after ordered groups.
func place(group Group) int {
	if group.Order == 0 {
		return 1 << 20
	}
	return group.Order
}

// Turned reports the result of enabling or disabling tools or groups for a profile.
type Turned struct {
	Tools []Def
	// Words a Targeter registrant turned on or off while their tools are not listed, such as "server:tool" on a stopped MCP server.
	Targeted  []string
	Unknown   []string
	Elsewhere []string
	// Notes tells, for each group in Elsewhere, where it is managed.
	Notes []string
	Said  string
}

// Turn enables or disables tools matched by name, title, toolset, or group title for cfg's profile.
// Externally managed groups are skipped and reported with the note that tells where each is managed.
func (t *Tools) Turn(cfg *config.Config, words []string, on bool) (Turned, error) {
	defs := t.Of(cfg)
	titles := Groups(defs)
	find := t.declared(cfg)
	groups := map[string]Group{}
	for _, title := range titles {
		if _, seen := groups[title]; !seen {
			groups[title] = find(title)
		}
	}
	var out Turned
	var names []string
	var failures []error
	for _, word := range words {
		found := false
		for _, def := range defs {
			title := titles[def.Toolset]
			if !strings.EqualFold(word, def.Name) && !strings.EqualFold(word, def.Label()) && !strings.EqualFold(word, def.Toolset) &&
				!strings.EqualFold(word, title) && !serverTool(word, def) {
				continue
			}
			found = true
			if group := groups[title]; group.External() {
				if !slices.Contains(out.Elsewhere, title) {
					out.Elsewhere = append(out.Elsewhere, title)
					out.Notes = append(out.Notes, group.Note())
				}
				continue
			}
			if slices.Contains(names, def.Name) {
				continue
			}
			names, out.Tools = append(names, def.Name), append(out.Tools, def)
		}
		if found {
			continue
		}
		// A tool that is not listed (an MCP server that is not connected) may still be addressed by the registrant that owns it.
		handled, err := t.root().target(cfg, word, on)
		switch {
		case err != nil:
			failures = append(failures, err)
		case handled:
			out.Targeted = append(out.Targeted, word)
		default:
			out.Unknown = append(out.Unknown, word)
		}
	}
	if len(names) > 0 {
		disabled := slices.DeleteFunc(cfg.GetStringSlice(toolsconfig.Disabled), func(name string) bool { return slices.Contains(names, name) })
		if !on {
			disabled = append(disabled, names...)
		}
		if err := Keep(cfg, disabled); err != nil {
			failures = append(failures, err)
		}
	}
	out.Said = said(out, on)
	return out, errors.Join(failures...)
}

// target asks the Targeter registrants, nested registries included, to turn word on or off, reporting whether one of them owns it.
func (r *Registry) target(cfg *config.Config, word string, on bool) (bool, error) {
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			if handled, err := nested.target(cfg, word, on); handled || err != nil {
				return handled, err
			}
			continue
		}
		if targeter, ok := registrant.(Targeter); ok {
			if handled, err := targeter.Target(cfg, word, on); handled || err != nil {
				return handled, err
			}
		}
	}
	return false, nil
}

// serverTool reports whether word addresses def as "server:tool", the MCP server name followed by the tool's name on that server.
func serverTool(word string, def Def) bool {
	server, tool, ok := strings.Cut(word, ":")
	if !ok || def.MCP == "" || !strings.EqualFold(server, def.MCP) || tool == "" {
		return false
	}
	name := strings.ToLower(def.Name)
	tool = strings.ToLower(tool)
	return name == tool || strings.HasSuffix(name, "__"+tool)
}

// Weights returns the estimated tokens each tool's definition adds to a request for the profile in cfg, keyed by tool name.
func (t *Tools) Weights(cfg *config.Config) map[string]int {
	defs := t.Of(cfg)
	env := &Env{Config: cfg}
	weights := make(map[string]int, len(defs))
	for _, def := range defs {
		if def.Schema != nil {
			weights[def.Name] = env.tokens("", Definitions([]Def{def}, env))
		}
	}
	return weights
}

// said formats a user-facing summary of a Turn result.
func said(out Turned, on bool) string {
	state := "off"
	if on {
		state = "on"
	}
	var parts []string
	switch len(out.Tools) {
	case 0:
	case 1:
		parts = append(parts, out.Tools[0].Label()+" is now "+state+".")
	default:
		titles := make([]string, len(out.Tools))
		for i, def := range out.Tools {
			titles[i] = def.Label()
		}
		parts = append(parts, "Turned "+state+" "+strs.Count(len(out.Tools), "tool")+": "+strings.Join(titles, ", ")+".")
	}
	for _, note := range out.Notes {
		if !slices.Contains(parts, note) {
			parts = append(parts, note)
		}
	}
	if len(out.Targeted) > 0 {
		parts = append(parts, "Turned "+state+" "+strs.And(out.Targeted)+", which applies when its server connects.")
	}
	if len(out.Unknown) > 0 {
		parts = append(parts, "Unknown tool or group: "+strs.Or(out.Unknown)+".")
	}
	return strings.Join(parts, " ")
}

// Keep stores the deduplicated, sorted list of disabled tool names in cfg.
func Keep(cfg *config.Config, disabled []string) error {
	list := slices.Compact(slices.Sorted(slices.Values(disabled)))
	return cfg.Set(toolsconfig.Disabled, anyList(list))
}

func anyList(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

// guardDisabled installs a config write guard so direct edits to disabled tools normalize through Keep.
func guardDisabled(cfg *config.Config) {
	cfg.Guard(toolsconfig.Disabled, config.Guard{Write: func(cfg *config.Config, key string, value any) (bool, error) {
		if value == nil || key != toolsconfig.Disabled {
			return false, nil
		}
		var names []string
		for _, item := range stringsOf(value) {
			if item = strings.TrimSpace(item); item != "" {
				names = append(names, item)
			}
		}
		return true, Keep(cfg, names)
	}})
}

// stringsOf converts a []string or []any slice into a []string.
func stringsOf(value any) []string {
	switch list := value.(type) {
	case []string:
		return list
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			if text, ok := item.(string); ok {
				out = append(out, text)
			}
		}
		return out
	}
	return nil
}
