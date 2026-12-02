package tools

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/toolsearch"
)

// A named set of tools the sessions of a place may be given: one its tools make by naming it as their Toolset, a composite made of other
// toolsets and single tools, or both, as a toolset a plugin declares members of beside the tools that name it
type Toolset struct {
	Name string
	// What a person calls it, the title of its tools' group when empty, and what it is for in a phrase
	Title, About string
	// Toolsets, composites and single tools it holds beside the tools that name it, by name; all holds every toolset
	Members []string
	// Left off every place until a person turns it on there, as tools few people want are: a composite that holds it brings it nowhere,
	// naming it directly does
	Off bool
	// Made by a person in the settings rather than declared by what icebath runs
	Own bool
}

// What the sessions of one place get of the tools until a person changes it there
type Bundle struct {
	// Place as its sessions record it, such as tui, telegram or cron; empty for the bundle of every place no other bundle is of
	Surface string
	// What a person calls the place, and what is done there in a phrase
	Title, About string
	// Toolset its sessions get, a composite of the toolsets that suit the place
	Toolset string
	// Its sessions also get every toolset of a plugin, an extension or an MCP server that no toolset icebath declares names, unless it is
	// off, as most places do; a place whose sessions take outside input as it comes, such as a webhook's, gets its toolset alone
	Open bool
	// Toolsets the place gets beside its toolset, those off everywhere else among them, such as the board's tools for its workers
	Adds []string
	// Toolsets the place goes without whatever brings them, such as sending messages for a program that calls the API
	Leaves []string
}

// Registrant that declares toolsets: composites, and what it knows of toolsets its tools make, such as that they stay off until asked for
type Toolsetter interface {
	Toolsets() []Toolset
}

// Registrant that declares what the sessions of places get of the tools
type Bundler interface {
	Bundles() []Bundle
}

// Every toolset the registrants declare, nested registries in their place, in the order they declare them
func (r *Registry) Toolsets() []Toolset {
	var out []Toolset
	for _, registrant := range r.registrants {
		if toolsetter, ok := registrant.(Toolsetter); ok {
			out = append(out, toolsetter.Toolsets()...)
		}
	}
	return out
}

// Every bundle the registrants declare, nested registries in their place, in the order they declare them
func (r *Registry) Bundles() []Bundle {
	var out []Bundle
	for _, registrant := range r.registrants {
		if bundler, ok := registrant.(Bundler); ok {
			out = append(out, bundler.Bundles()...)
		}
	}
	return out
}

// Bundle of the place: the first declared for it, else the first declared for every other place, else every toolset with those of
// plugins, as for a host no table of toolsets was registered with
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

// Word a toolset may hold for every toolset there is, and the other way alpha spelled it
const (
	Every    = "all"
	everyOne = "*"
)

// How a place came to hold a tool
type Reached int

const (
	// The toolset the place starts from, its own or the one a person picked
	ByBase Reached = iota
	// A toolset the place gets beside it
	ByAdds
	// A toolset of a plugin, an extension or an MCP server that an open place takes
	ByOpen
	// A person turned it on for the place
	ByOn
	// A run holds its session to the toolsets that brought it
	ByHeld
)

// A tool a place holds, how, and the toolsets that brought it, the outermost first, such as icebath-cli, debugging, terminal; none for a
// tool named on its own
type Origin struct {
	Def  Def
	By   Reached
	Path []string
}

// Where the tool comes from in words a person reads, such as From icebath-cli, debugging, terminal
func (o Origin) Said() string {
	path := strings.Join(o.Path, " › ")
	switch o.By {
	case ByAdds:
		return "Added for this place, by " + path
	case ByOpen:
		return "From " + path + ", which this place takes as a toolset of a plugin or a server"
	case ByOn:
		if path == "" {
			return "Turned on for this place"
		}
		return "Turned on for this place, by " + path
	case ByHeld:
		if path == "" {
			return "Named by the run"
		}
		return "Named by the run, by " + path
	}
	return "From " + path
}

// What the sessions of one place get of a profile's tools
type Selection struct {
	Surface string
	// Bundle of the place, the one of every other place for a place with none of its own
	Bundle Bundle
	// Toolset the selection starts from: the bundle's, or the one a person picked for the place
	Base string
	// Toolsets a run holds its session to in place of all the rest, nil while no run does
	Held []string
	// Toolsets, composites and tools a person turned on and off for the place
	On, Off []string
	// Tools the place's sessions get, by name
	Tools map[string]Origin
	// What its making names that is nothing, or a toolset that names itself, each a sentence
	Problems []string
}

// Whether the place's sessions get the tool of the name
func (s Selection) Holds(name string) bool {
	_, ok := s.Tools[name]
	return ok
}

// Every toolset of a profile by name, each resolving into the tools it comes to
type Sets struct {
	byName map[string]*set
	// Names in the order they are listed: those declared in the order they are, then those tools make, then the person's own
	order []string
	// The profile's tools by name
	tools map[string]Def
	// Names the toolsets icebath declares place: composites, their members, and what a bundle gives a place beside its toolset, none of
	// which an open place adds
	declared map[string]bool
	// Names of the person's own toolsets that take the name of one icebath has
	clashed []string
}

// One toolset of a profile as it resolves
type set struct {
	Toolset
	// Tools that name it as their toolset
	named []string
	// Why it is refused, as it names itself through other toolsets; empty when it is not
	cycle string
	// Members that name no toolset and no tool
	missing []string
}

// A toolset as a profile has it: what it is, the tools it comes to, and what in it is wrong
type Set struct {
	Toolset
	// Tools it comes to by name, each with the toolsets inside it that brought it, outermost first
	Tools map[string][]string
	// Tools that name it as their toolset
	Named []string
	// It names itself through other toolsets, said in a sentence, so its members are left out; empty when it does not
	Cycle string
	// Members that name no toolset and no tool
	Missing []string
	// A toolset of a plugin, an extension or an MCP server that no toolset icebath declares names, which an open place takes
	Loose bool
}

// Every toolset of the profile: those the registrants declare, those its tools make, and the person's own
func (r *Registry) Sets(cfg *config.Config) *Sets {
	own, _ := cfg.Get(toolsconfig.Toolsets).(map[string]any)
	return r.sets(cfg, own, cfg.Order(toolsconfig.Toolsets))
}

// The toolsets of the profile with the person's own as the table given has them, its names in the order given, then any it holds besides
// in order of name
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
		for _, member := range trimmed(declared.Members) {
			if !slices.Contains(at.Members, member) {
				at.Members = append(at.Members, member)
			}
			s.declared[member] = true
		}
		// A composite is placed by what holds it; a toolset only described stays one an open place takes, as alpha adds such toolsets
		if len(at.Members) > 0 {
			s.declared[name] = true
		}
	}
	// What a bundle gives a place beside its toolset is placed there alone
	for _, bundle := range root.Bundles() {
		for _, name := range bundle.Adds {
			s.declared[strings.TrimSpace(name)] = true
		}
	}
	profile := cfg.Profile()
	var defs []Def
	for _, def := range root.Tools() {
		// The tools of tool search are no tool of a toolset: the assembly puts them in place of those they find
		if def.Profile != "" && def.Profile != profile || toolsearch.Bridge(def.Name) {
			continue
		}
		if _, ok := s.tools[def.Name]; ok {
			continue
		}
		s.tools[def.Name], defs = def, append(defs, def)
		at := add(toolsetOf(def))
		at.named = append(at.named, def.Name)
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

// Toolset a tool belongs to: the one it names, else one of its own name
func toolsetOf(def Def) string {
	return cmp.Or(def.Toolset, def.Name)
}

// Whether the name is a toolset, a tool or the word for every toolset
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

// Marks every toolset that names itself through others, each with the chain it does so through in words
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
						s.byName[at].cycle = fmt.Sprintf("The toolset %s holds itself.", at)
						continue
					}
					s.byName[at].cycle = fmt.Sprintf("The toolset %s holds itself through %s.", at, strs.And(through))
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

// What a walk through toolsets found: the tools each with the toolsets that brought it, and what it met that names nothing or itself
type walk struct {
	sets *Sets
	into map[string][]string
	said []string
}

// Tells the problem once
func (w *walk) tell(problem string) {
	if !slices.Contains(w.said, problem) {
		w.said = append(w.said, problem)
	}
}

// Takes what the name comes to, the toolsets on the trail before it: a toolset its tools and its members, one that is off only when named
// directly; every toolset for all, but those on the trail and, inside one, all again; a tool itself. False when the name names nothing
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

// Tools the names come to, each named directly, with the toolsets that brought each; and what among them names nothing or itself
func (s *Sets) Resolve(names []string) (map[string][]string, []string) {
	w := &walk{sets: s, into: map[string][]string{}}
	for _, name := range trimmed(names) {
		if !w.take(name, nil, true, false) {
			w.tell(nothing(name))
		}
	}
	return w.into, w.said
}

// What a name that names no toolset or tool is said as
func nothing(name string) string {
	return fmt.Sprintf("No toolset or tool is called %s.", name)
}

// What a member of a toolset that names no toolset or tool is said as
func missing(set, member string) string {
	return fmt.Sprintf("The toolset %s holds %s, which names no toolset or tool.", set, member)
}

// What is wrong with the toolset, each a sentence as Problems says it of every toolset: that it holds itself, then each member that names
// nothing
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

// Every toolset of the profile in order, each resolved
func (s *Sets) List() []Set {
	out := make([]Set, 0, len(s.order))
	for _, name := range s.order {
		out = append(out, s.made(name))
	}
	return out
}

// The toolset of the name resolved, false when there is none
func (s *Sets) Find(name string) (Set, bool) {
	if _, ok := s.byName[name]; !ok {
		return Set{}, false
	}
	return s.made(name), true
}

// Whether the name is one of a toolset, a composite or a tool of the profile
func (s *Sets) Known(name string) bool {
	return s.names(strings.TrimSpace(name))
}

// The toolset of the name, which is one, resolved
func (s *Sets) made(name string) Set {
	at := s.byName[name]
	w := &walk{sets: s, into: map[string][]string{}}
	w.take(name, nil, true, false)
	return Set{Toolset: at.Toolset, Tools: w.into, Named: slices.Clone(at.named), Cycle: at.cycle, Missing: slices.Clone(at.missing),
		Loose: !s.declared[name] && !at.Own}
}

// Everything wrong with the toolsets of the profile, each a sentence: the person's own that take a name icebath has, those that hold
// themselves, and members that name nothing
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

// What a person changed of a place's tools, as the settings keep it
type choice struct {
	base    string
	on, off []string
}

// What the settings of the profile change of the place's tools
func chosen(cfg *config.Config, surface string) choice {
	places, _ := cfg.Get(toolsconfig.Places).(map[string]any)
	fields := cast.ToStringMap(places[surface])
	return choice{base: strings.TrimSpace(cast.ToString(fields[toolsconfig.PlaceBase])),
		on: trimmed(stringsOf(fields[toolsconfig.PlaceOn])), off: trimmed(stringsOf(fields[toolsconfig.PlaceOff]))}
}

// What the sessions of the place get of the profile's tools, the one answer every assembly and every page reads: a session a run holds to
// toolsets gets those alone; else the toolset the place starts from (a person's pick, else its bundle's), the toolsets its bundle adds, for
// an open bundle every toolset of a plugin, an extension or an MCP server no toolset icebath declares names and that is not off, less what
// the bundle leaves out, with what a person turned on there and less what they turned off
func (r *Registry) Select(cfg *config.Config, surface string) Selection {
	return r.Sets(cfg).Select(cfg, surface, r.BundleOf(surface))
}

// What the sessions of the place get of these toolsets, by the bundle given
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

// Tools the names come to for the profile, each named directly, with how each was reached; and what among them names nothing or itself.
// What delegate_task's toolsets, a job's and a batch's are read through, so a composite is understood wherever a toolset is named
func (r *Registry) Resolve(cfg *config.Config, names []string) (map[string]Origin, []string) {
	s := r.Sets(cfg)
	found, problems := s.Resolve(names)
	out := make(map[string]Origin, len(found))
	for tool, path := range found {
		out[tool] = Origin{Def: s.tools[tool], By: ByHeld, Path: path}
	}
	return out, problems
}

// A place whose sessions get tools: the name its sessions record as their source, and what a person calls it
type Place struct {
	Name, Title string
}

// Hands the host what tells the places runs come from, such as each chat app, a scheduled job and the API, so each is one a person may
// set the tools of
func (t *Tools) Placing(places func() []Place) {
	t.places.Store(&places)
}

// Every place a person may set the tools of, each with its bundle: those the bundles are of in the order they are declared, then the
// places runs come from that none is of, which take the bundle of every other place under their own name and title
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

// The place of the name, false when there is none
func (t *Tools) place(name string) (Bundle, bool) {
	for _, bundle := range t.Places() {
		if bundle.Surface == name {
			return bundle, true
		}
	}
	return Bundle{}, false
}

// Each place as a person picks it in the settings, by name with its title
func (t *Tools) placeOptions() []config.Option {
	var options []config.Option
	for _, bundle := range t.Places() {
		options = append(options, config.Option{Value: bundle.Surface, Title: bundle.Title})
	}
	return options
}

// Each toolset and tool of the profile as a person names it in the settings, the toolsets first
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

// A change of the tools of a place a person asks for
type Arrangement struct {
	// Toolset the place starts from in place of the one it comes with: nil keeps it, empty puts back the one it comes with
	Base *string
	// Toolsets, composites and tools to turn on or off for the place, as On says
	Turn []string
	On   bool
	// Puts the place back as shipped, every change of it dropped
	Reset bool
}

// Changes the tools of a place for the profile, the one way a place's tools change: what to tell the person
func (t *Tools) Arrange(cfg *config.Config, surface string, change Arrangement) (string, error) {
	bundle, ok := t.place(surface)
	if !ok {
		var names []string
		for _, known := range t.Places() {
			names = append(names, known.Surface)
		}
		return "", fmt.Errorf("No place is called %s. The places are %s.", surface, strs.And(names))
	}
	key := toolsconfig.Places + "." + surface
	if change.Reset {
		if err := cfg.Set(key, nil); err != nil {
			return "", err
		}
		return bundle.Title + " is back to the tools it comes with.", nil
	}
	sets := t.Sets(cfg)
	made := chosen(cfg, surface)
	var said []string
	if change.Base != nil {
		base := strings.TrimSpace(*change.Base)
		switch {
		case base == "" || base == bundle.Toolset:
			made.base = ""
			said = append(said, bundle.Title+" starts from the toolset it comes with, "+bundle.Toolset+".")
		case !sets.Known(base):
			return "", errors.New(nothing(base) + " Pick one of those on the Tools screen, under Toolsets.")
		default:
			made.base = base
			said = append(said, bundle.Title+" starts from "+base+".")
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

// Whether the place, with the change given, holds every tool the name comes to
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

// Whether the place, with the change given, holds any tool the name comes to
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

// What the place would get with the change given in place of the one the settings keep
func (s *Sets) selectWith(cfg *config.Config, surface string, bundle Bundle, made choice) Selection {
	entry := map[string]any{toolsconfig.PlaceBase: made.base, toolsconfig.PlaceOn: anyList(made.on), toolsconfig.PlaceOff: anyList(made.off)}
	// A copy of the table the settings read, so the trial changes nothing the settings hold
	kept, _ := cfg.Get(toolsconfig.Places).(map[string]any)
	places := make(map[string]any, len(kept)+1)
	maps.Copy(places, kept)
	places[surface] = entry
	return s.Select(cfg.With(&config.Layer{Values: map[string]any{toolsconfig.Places: places, toolsconfig.Held: false}}), surface, bundle)
}

// Takes every write a person asks for of their own toolsets, refusing one that would have a toolset hold itself or take the name of one
// icebath has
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
		return errors.New(strings.Join(refused, " ") + " Give your toolset another name, or take the toolset out of its own members.")
	}})
}

// What a person's own toolset that takes the name of one icebath has is said as
func clash(name string) string {
	return fmt.Sprintf("Your toolset %s has the name of a toolset icebath has, so it is left out.", name)
}
