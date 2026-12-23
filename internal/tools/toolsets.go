package tools

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
	"github.com/lotekrelay/icebath/v2/pkg/toolsearch"
)

// Toolset defines a named group of tools or nested toolsets assignable to surfaces.
type Toolset struct {
	Name string
	// Display title (defaults to group title) and short description.
	Title, About string
	// Toolset, composite, and individual tool names included in this set ("all" expands to all built-in toolsets).
	Members []string
	// Disabled by default on all surfaces unless explicitly requested by name (excluded from "all" and composites).
	Off bool
	// User-defined custom toolset from config rather than built-in.
	Own bool
	// Connected marks the toolset of an external connection, such as an MCP server: a declared one sets it, and the toolset its tools
	// imply gets it when they come from a connection (Def.MCP).
	Connected bool
}

// Bundle defines the default tool selection policy for a surface.
type Bundle struct {
	// Surface identifier (e.g., "tui", "telegram", "cron"), or empty for the fallback bundle on other surfaces.
	Surface string
	// Display title and short description of the surface.
	Title, About string
	// Base toolset applied to sessions on this surface.
	Toolset string
	// If true, non-Off plugin, extension, and MCP toolsets not claimed by other bundles are automatically included.
	Open bool
	// Extra toolsets included alongside Toolset (even if marked Off elsewhere, such as kanban tools for workers).
	Adds []string
	// Toolsets excluded regardless of source (such as messaging tools for API callers).
	Leaves []string
}

// Toolsetter is implemented by registrants that declare toolsets.
type Toolsetter interface {
	Toolsets() []Toolset
}

// Bundler is implemented by registrants that declare surface bundles.
type Bundler interface {
	Bundles() []Bundle
}

// Toolsets collects declared Toolsets across all Toolsetter registrants in registration order.
func (r *Registry) Toolsets() []Toolset {
	var out []Toolset
	for _, registrant := range r.registrants {
		if toolsetter, ok := registrant.(Toolsetter); ok {
			out = append(out, toolsetter.Toolsets()...)
		}
	}
	return out
}

// Bundles collects declared Bundles across all Bundler registrants in registration order.
func (r *Registry) Bundles() []Bundle {
	var out []Bundle
	for _, registrant := range r.registrants {
		if bundler, ok := registrant.(Bundler); ok {
			out = append(out, bundler.Bundles()...)
		}
	}
	return out
}

// BundleOf returns the Bundle matching surface, falling back to the default ("") bundle or an open "all" bundle.
func (r *Registry) BundleOf(surface string) Bundle {
	bundles := r.root().Bundles()
	for _, bundle := range bundles {
		if bundle.Surface == surface && surface != "" {
			return bundle
		}
	}
	for _, bundle := range bundles {
		if bundle.Surface == "" {
			return bundle
		}
	}
	return Bundle{Toolset: Every, Open: true}
}

// Wildcard tokens representing all non-custom toolsets.
const (
	Every    = "all"
	everyOne = "*"
)

// Reached records how a tool was included in a surface Selection.
type Reached int

const (
	// Included via the surface's base toolset.
	ByBase Reached = iota
	// Included via Bundle.Adds.
	ByAdds
	// Included automatically by an open bundle.
	ByOpen
	// Explicitly enabled by user settings for this surface.
	ByOn
	// Explicitly pinned by a run override (toolsconfig.Held).
	ByHeld
)

// Origin records a selected tool alongside how and through which toolset chain it was reached.
type Origin struct {
	Def  Def
	By   Reached
	Path []string
}

// Said formats a user-facing description of how the tool was selected.
func (o Origin) Said() string {
	path := strings.Join(o.Path, " › ")
	switch o.By {
	case ByAdds:
		return "Included for this surface via " + path
	case ByOpen:
		return "From " + path + " (accepted by this surface)"
	case ByOn:
		if path == "" {
			return "Enabled for this surface"
		}
		return "Enabled for this surface via " + path
	case ByHeld:
		if path == "" {
			return "Specified by the run"
		}
		return "Specified by the run via " + path
	}
	return "From " + path
}

// Selection is the resolved set of tools and provenance for a surface under a profile's settings.
type Selection struct {
	Surface string
	// Resolved bundle for this surface.
	Bundle Bundle
	// Active base toolset (user override or bundle default).
	Base string
	// Run-scoped override toolsets when toolsconfig.Held is set (nil otherwise).
	Held []string
	// Surface-level user enable/disable overrides.
	On, Off []string
	// Selected tools keyed by name.
	Tools map[string]Origin
	// Resolution errors (missing members or cycles).
	Problems []string
}

// Holds reports whether tool name is included in this Selection.
func (s Selection) Holds(name string) bool {
	_, ok := s.Tools[name]
	return ok
}

// Sets indexes all built-in, tool-implied, and custom toolsets for a profile.
type Sets struct {
	byName map[string]*set
	// Display order: declared toolsets, then tool-implied toolsets, then custom user toolsets.
	order []string
	// Profile-eligible tool definitions keyed by name.
	tools map[string]Def
	// Toolsets explicitly claimed by composites or Bundle.Adds (excluded from open-bundle auto-inclusion).
	declared map[string]bool
	// Custom toolset names rejected because they collide with built-in names or wildcards.
	clashed []string
}

// set stores internal resolution state for a single toolset.
type set struct {
	Toolset
	// Tool names directly referencing this toolset.
	named []string
	// Cycle error description if this toolset references itself.
	cycle string
	// Member names that match neither a toolset nor a tool.
	missing []string
}

// Set represents a resolved toolset with the tools it holds and how each one got there.
type Set struct {
	Toolset
	// Resolved tools keyed by name, mapped to the toolset inclusion path.
	Tools map[string][]string
	// Tool names directly referencing this toolset.
	Named []string
	// Cycle error sentence if self-referential, or empty.
	Cycle string
	// Member names that do not match any known toolset or tool.
	Missing []string
	// True if this is a non-custom toolset not claimed by any composite or Bundle.Adds (auto-included on open surfaces).
	Loose bool
}

// Sets builds and resolves all toolsets for cfg's profile.
func (r *Registry) Sets(cfg *config.Config) *Sets {
	own, _ := cfg.Get(toolsconfig.Toolsets).(map[string]any)
	return r.sets(cfg, own, cfg.Order(toolsconfig.Toolsets))
}

// sets resolves declared, tool-implied, and custom user toolsets in order.
func (r *Registry) sets(cfg *config.Config, own map[string]any, order []string) *Sets {
	root := r.root()
	s := &Sets{byName: map[string]*set{}, tools: map[string]Def{}, declared: map[string]bool{}}
	add := func(name string) *set {
		at, ok := s.byName[name]
		if !ok {
			at = &set{Toolset: Toolset{Name: name}}
			s.byName[name] = at
			s.order = append(s.order, name)
		}
		return at
	}
	for _, declared := range root.Toolsets() {
		name := strings.TrimSpace(declared.Name)
		if name == "" {
			continue
		}
		at := add(name)
		at.Title, at.About, at.Off = cmp.Or(at.Title, declared.Title), cmp.Or(at.About, declared.About), at.Off || declared.Off
		at.Connected = at.Connected || declared.Connected
		for _, member := range trimmed(declared.Members) {
			if !slices.Contains(at.Members, member) {
				at.Members = append(at.Members, member)
			}
			s.declared[member] = true
		}
		// Mark composites as declared, leaving metadata-only toolset descriptors loose for open bundles.
		if len(at.Members) > 0 {
			s.declared[name] = true
		}
	}
	// Mark bundle-specific additions as declared so open surfaces do not pull them in automatically.
	for _, bundle := range root.Bundles() {
		for _, name := range bundle.Adds {
			s.declared[strings.TrimSpace(name)] = true
		}
	}
	profile := cfg.Profile()
	var defs []Def
	for _, def := range root.Tools() {
		// Bridge tools are managed by Assemble and excluded from user toolsets.
		if def.Profile != "" && def.Profile != profile || toolsearch.Bridge(def.Name) {
			continue
		}
		if _, ok := s.tools[def.Name]; ok {
			continue
		}
		s.tools[def.Name], defs = def, append(defs, def)
		at := add(toolsetOf(def))
		at.named = append(at.named, def.Name)
		at.Connected = at.Connected || def.MCP != ""
	}
	groups := Groups(defs)
	for _, name := range s.order {
		if at := s.byName[name]; at.Title == "" {
			at.Title = cmp.Or(groups[name], strs.Capital(strings.NewReplacer("_", " ", "-", " ").Replace(name)))
		}
	}
	names := slices.Clone(order)
	for _, name := range slices.Sorted(maps.Keys(own)) {
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	for _, name := range names {
		entry, ok := own[name]
		if !ok {
			continue
		}
		if _, taken := s.byName[name]; taken || name == Every || name == everyOne {
			s.clashed = append(s.clashed, name)
			continue
		}
		fields := cast.ToStringMap(entry)
		at := add(name)
		at.Own, at.Title = true, name
		at.About = strings.TrimSpace(cast.ToString(fields[toolsconfig.SetAbout]))
		at.Members = strs.Unique(trimmed(stringsOf(fields[toolsconfig.SetMembers])))
	}
	for _, name := range s.order {
		at := s.byName[name]
		for _, member := range at.Members {
			if !s.names(member) {
				at.missing = append(at.missing, member)
			}
		}
	}
	s.cycles()
	return s
}

// toolsetOf returns def.Toolset, or def.Name if empty.
func toolsetOf(def Def) string {
	return cmp.Or(def.Toolset, def.Name)
}

// names reports whether name matches a known toolset, tool, or wildcard.
func (s *Sets) names(name string) bool {
	if name == Every || name == everyOne {
		return true
	}
	if _, ok := s.byName[name]; ok {
		return true
	}
	_, ok := s.tools[name]
	return ok
}

// cycles detects self-referential toolset loops via DFS and records cycle descriptions.
func (s *Sets) cycles() {
	const (
		unseen = iota
		open
		done
	)
	state := map[string]int{}
	var stack []string
	var visit func(name string)
	visit = func(name string) {
		state[name] = open
		stack = append(stack, name)
		for _, member := range s.byName[name].Members {
			if _, ok := s.byName[member]; !ok {
				continue
			}
			switch state[member] {
			case unseen:
				visit(member)
			case open:
				loop := stack[slices.Index(stack, member):]
				for i, at := range loop {
					if s.byName[at].cycle != "" {
						continue
					}
					through := append(slices.Clone(loop[i+1:]), loop[:i]...)
					if len(through) == 0 {
						s.byName[at].cycle = fmt.Sprintf("The toolset %s includes itself.", at)
						continue
					}
					s.byName[at].cycle = fmt.Sprintf("The toolset %s includes itself through %s.", at, strs.And(through))
				}
			}
		}
		stack = stack[:len(stack)-1]
		state[name] = done
	}
	for _, name := range s.order {
		if state[name] == unseen {
			visit(name)
		}
	}
}

// walk accumulates resolved tool inclusion paths and problems during toolset traversal.
type walk struct {
	sets *Sets
	into map[string][]string
	said []string
}

// tell records a problem message once.
func (w *walk) tell(problem string) {
	if !slices.Contains(w.said, problem) {
		w.said = append(w.said, problem)
	}
}

// take recursively expands name into w.into, skipping Off sets unless direct is true and skipping custom sets under wildcards.
func (w *walk) take(name string, trail []string, direct, every bool) bool {
	name = strings.TrimSpace(name)
	if name == Every || name == everyOne {
		if every {
			return true
		}
		for _, other := range w.sets.order {
			if !slices.Contains(trail, other) && !w.sets.byName[other].Own {
				w.take(other, trail, false, true)
			}
		}
		return true
	}
	if at, ok := w.sets.byName[name]; ok {
		if at.Off && !direct {
			return true
		}
		path := append(slices.Clone(trail), name)
		for _, tool := range at.named {
			if _, held := w.into[tool]; !held {
				w.into[tool] = path
			}
		}
		if at.cycle != "" {
			w.tell(at.cycle)
			return true
		}
		for _, member := range at.Members {
			if !w.take(member, path, false, every) {
				w.tell(missing(name, member))
			}
		}
		return true
	}
	if _, ok := w.sets.tools[name]; ok {
		if _, held := w.into[name]; !held {
			w.into[name] = slices.Clone(trail)
		}
		return true
	}
	return false
}

// Resolve expands names into resolved tool inclusion paths and problem messages.
func (s *Sets) Resolve(names []string) (map[string][]string, []string) {
	w := &walk{sets: s, into: map[string][]string{}}
	for _, name := range trimmed(names) {
		if !w.take(name, nil, true, false) {
			w.tell(nothing(name))
		}
	}
	return w.into, w.said
}

// nothing formats an unknown toolset/tool error message.
func nothing(name string) string {
	return fmt.Sprintf("No toolset or tool is called %s.", name)
}

// missing formats an unknown toolset member error message.
func missing(set, member string) string {
	return fmt.Sprintf("The toolset %s includes %s, which is not a toolset or tool.", set, member)
}

// Problems returns cycle and missing-member error sentences for s.
func (s Set) Problems() []string {
	var out []string
	if s.Cycle != "" {
		out = append(out, s.Cycle)
	}
	for _, member := range s.Missing {
		out = append(out, missing(s.Name, member))
	}
	return out
}

// List returns all resolved toolsets in display order.
func (s *Sets) List() []Set {
	out := make([]Set, 0, len(s.order))
	for _, name := range s.order {
		out = append(out, s.made(name))
	}
	return out
}

// Find resolves and returns the named toolset, or false if absent.
func (s *Sets) Find(name string) (Set, bool) {
	if _, ok := s.byName[name]; !ok {
		return Set{}, false
	}
	return s.made(name), true
}

// Known reports whether name matches a known toolset, composite, or tool.
func (s *Sets) Known(name string) bool {
	return s.names(strings.TrimSpace(name))
}

// made builds a resolved Set snapshot for an existing toolset name.
func (s *Sets) made(name string) Set {
	at := s.byName[name]
	w := &walk{sets: s, into: map[string][]string{}}
	w.take(name, nil, true, false)
	return Set{Toolset: at.Toolset, Tools: w.into, Named: slices.Clone(at.named), Cycle: at.cycle, Missing: slices.Clone(at.missing),
		Loose: !s.declared[name] && !at.Own}
}

// Problems returns all name conflicts, cycles, and missing members across all toolsets in s.
func (s *Sets) Problems() []string {
	var out []string
	for _, name := range s.clashed {
		out = append(out, clash(name))
	}
	for _, name := range s.order {
		at := s.byName[name]
		if at.cycle != "" {
			out = append(out, at.cycle)
		}
		for _, member := range at.missing {
			out = append(out, missing(name, member))
		}
	}
	return out
}

// choice stores user-configured base, enabled, and disabled overrides for a surface.
type choice struct {
	base    string
	on, off []string
}

// chosen reads surface overrides from cfg.
func chosen(cfg *config.Config, surface string) choice {
	places, _ := cfg.Get(toolsconfig.Places).(map[string]any)
	fields := cast.ToStringMap(places[surface])
	return choice{base: strings.TrimSpace(cast.ToString(fields[toolsconfig.PlaceBase])),
		on: trimmed(stringsOf(fields[toolsconfig.PlaceOn])), off: trimmed(stringsOf(fields[toolsconfig.PlaceOff]))}
}

// Select resolves the effective tool Selection for surface under cfg's profile.
func (r *Registry) Select(cfg *config.Config, surface string) Selection {
	return r.Sets(cfg).Select(cfg, surface, r.BundleOf(surface))
}

// Select resolves the effective tool Selection for surface using bundle and cfg.
func (s *Sets) Select(cfg *config.Config, surface string, bundle Bundle) Selection {
	sel := Selection{Surface: surface, Bundle: bundle, Tools: map[string]Origin{}}
	w := &walk{sets: s}
	take := func(name string, by Reached, direct bool) {
		w.into = map[string][]string{}
		if !w.take(name, nil, direct, false) {
			w.tell(nothing(name))
		}
		for tool, path := range w.into {
			if _, held := sel.Tools[tool]; !held {
				sel.Tools[tool] = Origin{Def: s.tools[tool], By: by, Path: path}
			}
		}
	}
	drop := func(name string) {
		w.into = map[string][]string{}
		if !w.take(name, nil, true, false) {
			w.tell(nothing(name))
		}
		for tool := range w.into {
			delete(sel.Tools, tool)
		}
	}
	if cfg.GetBool(toolsconfig.Held) {
		sel.Held = trimmed(cfg.GetStringSlice(toolsconfig.Only))
		if sel.Held == nil {
			sel.Held = []string{}
		}
		for _, name := range sel.Held {
			take(name, ByHeld, true)
		}
		sel.Problems = w.said
		return sel
	}
	made := chosen(cfg, surface)
	sel.Base, sel.On, sel.Off = cmp.Or(made.base, bundle.Toolset), made.on, made.off
	if sel.Base != "" {
		take(sel.Base, ByBase, true)
	}
	for _, name := range bundle.Adds {
		take(name, ByAdds, true)
	}
	if bundle.Open {
		for _, name := range s.order {
			if at := s.byName[name]; !s.declared[name] && !at.Own && !at.Off {
				take(name, ByOpen, false)
			}
		}
	}
	for _, name := range bundle.Leaves {
		drop(name)
	}
	for _, name := range sel.On {
		take(name, ByOn, true)
	}
	for _, name := range sel.Off {
		drop(name)
	}
	sel.Problems = w.said
	return sel
}

// Resolve expands names directly into tool provenance origins and problem messages (used by delegate_task, cron jobs, and batches).
func (r *Registry) Resolve(cfg *config.Config, names []string) (map[string]Origin, []string) {
	s := r.Sets(cfg)
	found, problems := s.Resolve(names)
	out := make(map[string]Origin, len(found))
	for tool, path := range found {
		out[tool] = Origin{Def: s.tools[tool], By: ByHeld, Path: path}
	}
	return out, problems
}

// Place identifies a configurable runtime surface (chat app, cron, API, etc.) and its display title.
type Place struct {
	Name, Title string
}

// Placing registers a callback supplying additional runtime surfaces to expose in Places settings.
func (t *Tools) Placing(places func() []Place) {
	t.places.Store(&places)
}

// Places returns all configurable surface bundles, combining declared Bundles with dynamic Placing surfaces.
func (t *Tools) Places() []Bundle {
	var out []Bundle
	seen := map[string]bool{}
	for _, bundle := range t.Bundles() {
		if bundle.Surface == "" || seen[bundle.Surface] {
			continue
		}
		seen[bundle.Surface] = true
		out = append(out, bundle)
	}
	told := t.places.Load()
	if told == nil {
		return out
	}
	rest := t.BundleOf("")
	for _, place := range (*told)() {
		if place.Name == "" || seen[place.Name] {
			continue
		}
		seen[place.Name] = true
		bundle := rest
		bundle.Surface, bundle.Title = place.Name, cmp.Or(place.Title, place.Name)
		out = append(out, bundle)
	}
	return out
}

// place returns the Bundle for surface name, or false if unknown.
func (t *Tools) place(name string) (Bundle, bool) {
	for _, bundle := range t.Places() {
		if bundle.Surface == name {
			return bundle, true
		}
	}
	return Bundle{}, false
}

// placeOptions returns config dropdown options for all configurable surfaces.
func (t *Tools) placeOptions() []config.Option {
	var options []config.Option
	for _, bundle := range t.Places() {
		options = append(options, config.Option{Value: bundle.Surface, Title: bundle.Title})
	}
	return options
}

// setOptions returns config options for all toolsets followed by standalone tools.
func (t *Tools) setOptions(values *config.Config) []config.Option {
	sets := t.Sets(values)
	var options []config.Option
	for _, set := range sets.List() {
		options = append(options, config.Option{Value: set.Name, Title: set.Title, About: set.About})
	}
	for _, name := range slices.Sorted(maps.Keys(sets.tools)) {
		if _, taken := sets.byName[name]; !taken {
			def := sets.tools[name]
			options = append(options, config.Option{Value: name, Title: def.Label(), About: def.About})
		}
	}
	return options
}

// Arrangement specifies surface toolset and tool overrides to apply via Arrange.
type Arrangement struct {
	// New base toolset name (nil leaves unchanged, and "" restores the bundle default).
	Base *string
	// Toolset or tool names to enable or disable according to On.
	Turn []string
	On   bool
	// Clears all overrides for the surface and restores bundle defaults.
	Reset bool
}

// Arrange updates surface tool overrides in cfg and returns a user-facing summary message.
func (t *Tools) Arrange(cfg *config.Config, surface string, change Arrangement) (string, error) {
	bundle, ok := t.place(surface)
	if !ok {
		var names []string
		for _, known := range t.Places() {
			names = append(names, known.Surface)
		}
		return "", fmt.Errorf("Unknown place %q. Valid places: %s.", surface, strs.And(names))
	}
	key := toolsconfig.Places + "." + surface
	if change.Reset {
		if err := cfg.Set(key, nil); err != nil {
			return "", err
		}
		return "Reset " + bundle.Title + " to its default toolsets.", nil
	}
	sets := t.Sets(cfg)
	made := chosen(cfg, surface)
	var said []string
	if change.Base != nil {
		base := strings.TrimSpace(*change.Base)
		switch {
		case base == "" || base == bundle.Toolset:
			made.base = ""
			said = append(said, bundle.Title+" now uses its default toolset, "+bundle.Toolset+".")
		case !sets.Known(base):
			return "", errors.New(nothing(base) + " Choose one of the toolsets /tools list shows.")
		default:
			made.base = base
			said = append(said, bundle.Title+" now uses base toolset "+base+".")
		}
	}
	var unknown, turned []string
	for _, word := range trimmed(change.Turn) {
		if !sets.Known(word) {
			unknown = append(unknown, word)
			continue
		}
		turned = append(turned, word)
		trial := made
		if change.On {
			trial.off = slices.DeleteFunc(slices.Clone(made.off), func(name string) bool { return name == word })
			if !sets.holdsAll(cfg, surface, bundle, trial, word) && !slices.Contains(trial.on, word) {
				trial.on = append(slices.Clone(trial.on), word)
			}
		} else {
			trial.on = slices.DeleteFunc(slices.Clone(made.on), func(name string) bool { return name == word })
			if sets.holdsAny(cfg, surface, bundle, trial, word) && !slices.Contains(trial.off, word) {
				trial.off = append(slices.Clone(trial.off), word)
			}
		}
		made = trial
	}
	if len(unknown) > 0 && len(turned) == 0 && change.Base == nil {
		return "", errors.New(nothing(strs.Or(unknown)))
	}
	entry := map[string]any{}
	if made.base != "" {
		entry[toolsconfig.PlaceBase] = made.base
	}
	if len(made.on) > 0 {
		entry[toolsconfig.PlaceOn] = anyList(made.on)
	}
	if len(made.off) > 0 {
		entry[toolsconfig.PlaceOff] = anyList(made.off)
	}
	var value any = entry
	if len(entry) == 0 {
		value = nil
	}
	if err := cfg.Set(key, value); err != nil {
		return "", err
	}
	if len(turned) > 0 {
		state := "off"
		if change.On {
			state = "on"
		}
		said = append(said, fmt.Sprintf("Turned %s for %s: %s.", state, bundle.Title, strings.Join(turned, ", ")))
	}
	if len(unknown) > 0 {
		said = append(said, nothing(strs.Or(unknown)))
	}
	return strings.Join(said, " "), nil
}

// holdsAll reports whether surface with override choice includes every tool resolved by name.
func (s *Sets) holdsAll(cfg *config.Config, surface string, bundle Bundle, made choice, name string) bool {
	held := s.selectWith(cfg, surface, bundle, made)
	found, _ := s.Resolve([]string{name})
	for tool := range found {
		if !held.Holds(tool) {
			return false
		}
	}
	return len(found) > 0
}

// holdsAny reports whether surface with override choice includes any tool resolved by name.
func (s *Sets) holdsAny(cfg *config.Config, surface string, bundle Bundle, made choice, name string) bool {
	held := s.selectWith(cfg, surface, bundle, made)
	found, _ := s.Resolve([]string{name})
	for tool := range found {
		if held.Holds(tool) {
			return true
		}
	}
	return false
}

// selectWith evaluates a trial choice override without mutating cfg.
func (s *Sets) selectWith(cfg *config.Config, surface string, bundle Bundle, made choice) Selection {
	entry := map[string]any{toolsconfig.PlaceBase: made.base, toolsconfig.PlaceOn: anyList(made.on), toolsconfig.PlaceOff: anyList(made.off)}
	// Clone the places map so the trial overlay does not mutate stored settings.
	kept, _ := cfg.Get(toolsconfig.Places).(map[string]any)
	places := make(map[string]any, len(kept)+1)
	maps.Copy(places, kept)
	places[surface] = entry
	return s.Select(cfg.With(&config.Layer{Values: map[string]any{toolsconfig.Places: places, toolsconfig.Held: false}}), surface, bundle)
}

// guardToolsets validates writes to custom toolsets, rejecting cycles and built-in name collisions.
func (t *Tools) guardToolsets(cfg *config.Config) {
	cfg.Guard(toolsconfig.Toolsets, config.Guard{Check: func(cfg *config.Config, key string, value any) error {
		own := cast.ToStringMap(cfg.Get(toolsconfig.Toolsets))
		table := make(map[string]any, len(own))
		for name, entry := range own {
			table[name] = entry
		}
		rest, _ := strings.CutPrefix(key, toolsconfig.Toolsets)
		name, field, _ := strings.Cut(strings.TrimPrefix(rest, "."), ".")
		switch {
		case name == "":
			table = cast.ToStringMap(value)
		case field == "" && value == nil:
			delete(table, name)
		case field == "":
			table[name] = value
		default:
			entry := cast.ToStringMap(table[name])
			fields := make(map[string]any, len(entry)+1)
			for k, v := range entry {
				fields[k] = v
			}
			fields[field] = value
			table[name] = fields
		}
		sets := t.sets(cfg, table, cfg.Order(toolsconfig.Toolsets))
		var refused []string
		for _, clashed := range sets.clashed {
			if name == "" || clashed == name {
				refused = append(refused, clash(clashed))
			}
		}
		for _, at := range sets.order {
			if own := sets.byName[at]; own.Own && own.cycle != "" && (name == "" || at == name) {
				refused = append(refused, own.cycle)
			}
		}
		if len(refused) == 0 {
			return nil
		}
		return errors.New(strings.Join(refused, " ") + " Choose another name or remove the cycle from its members.")
	}})
}

// clash formats a built-in name collision error for a custom toolset.
func clash(name string) string {
	return fmt.Sprintf("Custom toolset %s conflicts with a built-in toolset and was skipped.", name)
}
