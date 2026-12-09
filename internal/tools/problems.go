package tools

import (
	"cmp"
	"errors"
	"maps"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/internal/tools/diff"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What is wrong with the tools of a place
type placeTrouble int

const (
	// A name the place's settings hold is not a toolset or tool
	troubleUnknown placeTrouble = iota + 1
	// A toolset or tool the place's settings start from or turn on can run, but never in the place's sessions
	troubleUnoffered
	// A name the place's settings turn both on and off
	troubleBoth
	// The place's sessions get no tool
	troubleBare
	// No place's sessions get a tool
	troubleEveryBare
)

// What is wrong with the tools of one place as its saved settings make them, or with those of every place, as the check of the saved
// settings and the tools doctor tell it
type PlaceProblem struct {
	// Place it is of, the zero bundle for one of every place
	Place Bundle
	// Name in the place's settings it is about, empty for sessions that get no tool
	Name string
	// What is wrong, and what sets it right, a sentence each
	Said, Fix string
	// Names it the same from one check to the next, such as unknown:telegram:on:webb
	Key string
	// What is wrong, and the field of the place's settings that holds the name
	trouble placeTrouble
	field   string
}

// A name a place's settings start from or turn on that is a toolset or tool, the field that holds it, and the tools it comes to
type placePick struct {
	field, name string
	tools       []string
}

// One place as its saved settings make it, while its problems are found: what the settings change of it, what its sessions get, the names
// it starts from or turns on that are toolsets or tools, and whether its sessions are offered each tool of those that can run somewhere
type placeView struct {
	bundle  Bundle
	made    choice
	held    Selection
	picks   []placePick
	offered map[string]bool
}

// What is wrong with the tools of every place a user may set them for, as the saved settings make them, in the order of the places. For
// each place: a toolset it is set to start from and names it turns on or off that are not a toolset or tool, a toolset or tool it starts
// from or turns on that can run elsewhere but is never offered in its sessions, names it turns both on and off, and then whether its
// sessions get no tool, which is said once for every place when no place's sessions get one. The toolset a place comes with and what its
// bundle adds and leaves out are never named: they are what icebath ships, not a saved setting
func (t *Tools) PlaceProblems(cfg *config.Config) []PlaceProblem {
	sets := t.Sets(cfg)
	places := t.Places()
	views := make([]placeView, len(places))
	// Each tool a pick comes to, once, which is asked whether it can run in a session of no place
	var checked []string
	seen := map[string]bool{}
	for i, bundle := range places {
		made := chosen(cfg, bundle.Surface)
		view := placeView{bundle: bundle, made: made, held: sets.Select(cfg, bundle.Surface, bundle)}
		pick := func(field, name string) {
			if name == Every || name == everyOne || !sets.names(name) {
				return
			}
			found, _ := sets.Resolve([]string{name})
			tools := slices.Sorted(maps.Keys(found))
			view.picks = append(view.picks, placePick{field: field, name: name, tools: tools})
			for _, tool := range tools {
				if !seen[tool] {
					seen[tool] = true
					checked = append(checked, tool)
				}
			}
		}
		if made.base != "" && made.base != bundle.Toolset {
			pick(toolsconfig.PlaceBase, made.base)
		}
		for _, name := range strs.Unique(made.on) {
			if !slices.Contains(made.off, name) {
				pick(toolsconfig.PlaceOn, name)
			}
		}
		views[i] = view
	}
	// Whether each tool can run somewhere: turned on and able to run in a session of no place, so a place whose sessions it is not offered
	// in turns it away by its check
	off := disabledSet(cfg)
	anywhere := (&Env{Config: cfg}).Fresh()
	can := make([]bool, len(checked))
	each(len(checked), func(i int) {
		def := sets.tools[checked[i]]
		can[i] = !off[def.Name] && runsFor(def, anywhere)
	})
	runs := make(map[string]bool, len(checked))
	for i, tool := range checked {
		runs[tool] = can[i]
	}
	for i := range views {
		view := &views[i]
		var asked []string
		for _, picked := range view.picks {
			for _, tool := range picked.tools {
				if runs[tool] && !slices.Contains(asked, tool) {
					asked = append(asked, tool)
				}
			}
		}
		here := (&Env{Config: cfg, Platform: view.bundle.Surface}).Fresh()
		shown := make([]bool, len(asked))
		each(len(asked), func(j int) { shown[j] = runsFor(sets.tools[asked[j]], here) })
		view.offered = make(map[string]bool, len(asked))
		for j, tool := range asked {
			view.offered[tool] = shown[j]
		}
	}
	known := strs.Unique(append(slices.Clone(sets.order), slices.Sorted(maps.Keys(sets.tools))...))
	var out []PlaceProblem
	bare := 0
	for _, view := range views {
		out = append(out, view.problems(cfg, sets, known, runs)...)
		if empty, ok := view.bare(); ok {
			out = append(out, empty)
			bare++
		}
	}
	if len(places) > 1 && bare == len(places) {
		out = slices.DeleteFunc(out, func(p PlaceProblem) bool { return p.trouble == troubleBare })
		out = append(out, PlaceProblem{Said: "The agent has no tools in any place.", Fix: "Turn toolsets on for the places on the Tools " +
			"screen, under Places, or put every place back as shipped.", Key: "empty", trouble: troubleEveryBare})
	}
	return out
}

// What is wrong with the names the place's settings hold: the toolset it is set to start from, then each name it turns on, then each it
// turns off
func (v placeView) problems(cfg *config.Config, sets *Sets, known []string, runs map[string]bool) []PlaceProblem {
	title, surface := v.bundle.Title, v.bundle.Surface
	var out []PlaceProblem
	// A name that is not a toolset or tool, with the one most like it that a user may have meant, otherwise the one given
	unknown := func(field, name, said, fix, meant string) {
		if like := diff.Close(name, known, 1, 0.6); len(like) > 0 {
			meant = like[0]
		}
		if meant != "" {
			fix = "Did you mean " + meant + "? " + fix
		}
		out = append(out, PlaceProblem{Place: v.bundle, Name: name, Said: said, Fix: fix, Key: "unknown:" + surface + ":" + field + ":" + name,
			trouble: troubleUnknown, field: field})
	}
	// What the sessions of the place get of a toolset or tool whose tools are never offered there
	unseen := func(name string) string {
		if _, set := sets.byName[name]; set {
			return "none of its tools is offered there."
		}
		return "the tool is never offered there."
	}
	unoffered := func(field, name, said, fix string) {
		out = append(out, PlaceProblem{Place: v.bundle, Name: name, Said: said, Fix: fix, Key: "unoffered:" + surface + ":" + field + ":" + name,
			trouble: troubleUnoffered, field: field})
	}
	if base := v.made.base; base != "" && base != v.bundle.Toolset {
		switch {
		case !sets.names(base):
			// The toolset the place comes with is what a user most likely meant, unless it is not one either
			shipped := ""
			if sets.names(v.bundle.Toolset) {
				shipped = v.bundle.Toolset
			}
			unknown(toolsconfig.PlaceBase, base, title+" is set to start from "+base+", which is not a toolset or tool.", "Pick the toolset "+
				title+" starts from on the Tools screen, under Places, or put the place back as shipped.", shipped)
		case v.never(base, runs):
			unoffered(toolsconfig.PlaceBase, base, title+" is set to start from "+base+", but "+unseen(base), "Pick another toolset for "+title+
				" to start from on the Tools screen, under Places, or put the place back as shipped.")
		}
	}
	for _, name := range strs.Unique(v.made.on) {
		switch {
		case !sets.names(name):
			unknown(toolsconfig.PlaceOn, name, name+" is turned on for "+title+", but it is not a toolset or tool.", "Take "+name+" out of "+
				placeSetting(cfg, toolsconfig.PlaceOn, title)+", or put the place back as shipped on the Tools screen.", "")
		case slices.Contains(v.made.off, name):
			out = append(out, PlaceProblem{Place: v.bundle, Name: name, Said: name + " is turned both on and off for " + title +
				", so it stays off.", Fix: "Take it out of " + placeSetting(cfg, toolsconfig.PlaceOn, title) + ", or out of " +
				placeField(cfg, toolsconfig.PlaceOff) + " there.", Key: "both:" + surface + ":" + name, trouble: troubleBoth,
				field: toolsconfig.PlaceOn})
		case v.never(name, runs):
			unoffered(toolsconfig.PlaceOn, name, name+" is turned on for "+title+", but "+unseen(name), "Turn "+name+" off for "+title+
				" on the Tools screen, under Places.")
		}
	}
	for _, name := range strs.Unique(v.made.off) {
		if !sets.names(name) {
			unknown(toolsconfig.PlaceOff, name, name+" is turned off for "+title+", but it is not a toolset or tool.", "Take "+name+" out of "+
				placeSetting(cfg, toolsconfig.PlaceOff, title)+", or put the place back as shipped on the Tools screen.", "")
		}
	}
	return out
}

// Whether the place starts from or turns on the toolset or tool of the name, and of the tools it comes to some can run elsewhere while
// none is offered in the place's sessions
func (v placeView) never(name string, runs map[string]bool) bool {
	for _, picked := range v.picks {
		if picked.name != name {
			continue
		}
		somewhere := false
		for _, tool := range picked.tools {
			if v.offered[tool] {
				return false
			}
			somewhere = somewhere || runs[tool]
		}
		return somewhere
	}
	return false
}

// The problem of a place whose sessions get no tool: it holds none, or only tools of its picks that can run elsewhere and are never
// offered there. false while they get one: a tool its picks do not bring is taken as offered, as what icebath ships is
func (v placeView) bare() (PlaceProblem, bool) {
	for tool := range v.held.Tools {
		if shown, asked := v.offered[tool]; !asked || shown {
			return PlaceProblem{}, false
		}
	}
	title := v.bundle.Title
	return PlaceProblem{Place: v.bundle, Said: "The agent has no tools in " + title + ".", Fix: "Turn toolsets on for " + title +
		" on the Tools screen, under Places, or put the place back as shipped.", Key: "empty:" + v.bundle.Surface, trouble: troubleBare}, true
}

// Whether the tool can run for the env: set up, and its check passing. A check that needs a session to answer counts as one that can, as
// a session asks it in one
func runsFor(def Def, env *Env) (can bool) {
	if def.Schema == nil || def.Handler == nil {
		return false
	}
	if def.Check == nil {
		return true
	}
	defer func() {
		if recover() != nil {
			can = true
		}
	}()
	return def.Check(env)
}

// Title the settings give the field of a place's settings, such as Turned on, its key when the settings give none
func placeField(cfg *config.Config, field string) string {
	if _, setting, ok := cfg.Setting(toolsconfig.Places); ok && setting.Entry != nil {
		for _, declared := range setting.Entry.Fields {
			if declared.Key == field && declared.Title != "" {
				return declared.Title
			}
		}
	}
	return field
}

// Where a user changes the field of the place's settings, such as Turned on for Telegram, in Places under Tools in /settings, by the titles
// the settings give
func placeSetting(cfg *config.Config, field, title string) string {
	section, setting, _ := cfg.Setting(toolsconfig.Places)
	return placeField(cfg, field) + " for " + title + ", in " + cmp.Or(setting.Title, toolsconfig.Places) + " under " +
		cmp.Or(section.Title, toolsconfig.Key) + " in /settings"
}

// The problems of the places' tools as the check of the saved settings says them, each a sentence of what is wrong and one of what sets
// it right
func (t *Tools) Problems(cfg *config.Config) []string {
	problems := t.PlaceProblems(cfg)
	out := make([]string, len(problems))
	for i, problem := range problems {
		out[i] = problem.Said + " " + problem.Fix
	}
	return out
}

// Sets the problem right in the place's settings, saying what it did: a place set to start from a name that is not a toolset or tool, or
// from one whose tools are never offered there, goes back to the toolset it comes with; a name turned on or off that is not a toolset or
// tool, turned on where its tools are never offered, or turned off as well, is taken out of the list that turns it on, or off; and a place
// whose sessions get no tool is put back as shipped, every place when none gets one
func (t *Tools) Repair(cfg *config.Config, problem PlaceProblem) (string, error) {
	surface := problem.Place.Surface
	switch {
	case problem.trouble == troubleEveryBare:
		if err := cfg.Set(toolsconfig.Places, nil); err != nil {
			return "", err
		}
		return "Every place is back to the tools it comes with.", nil
	case problem.trouble == troubleBare:
		return t.Arrange(cfg, surface, Arrangement{Reset: true})
	case problem.trouble == 0 || surface == "" || problem.Name == "":
		return "", errors.New("The problem names no place whose tools can be set right.")
	case problem.field == toolsconfig.PlaceBase:
		shipped := ""
		return t.Arrange(cfg, surface, Arrangement{Base: &shipped})
	}
	made := chosen(cfg, surface)
	without := func(names []string) []string {
		return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return name == problem.Name })
	}
	var kept []string
	switch problem.field {
	case toolsconfig.PlaceOn:
		made.on = without(made.on)
		kept = made.on
	case toolsconfig.PlaceOff:
		made.off = without(made.off)
		kept = made.off
	default:
		return "", errors.New("The problem names no place whose tools can be set right.")
	}
	// A place that keeps no change of its own is taken out of the settings, as one put back as shipped is
	key := toolsconfig.Places + "." + surface
	var err error
	switch {
	case made.base == "" && len(made.on) == 0 && len(made.off) == 0:
		err = cfg.Set(key, nil)
	case len(kept) == 0:
		err = cfg.Set(key+"."+problem.field, nil)
	default:
		err = cfg.Set(key+"."+problem.field, anyList(kept))
	}
	if err != nil {
		return "", err
	}
	said := "Took " + problem.Name + " out of " + placeField(cfg, problem.field) + " for " + problem.Place.Title
	if problem.trouble == troubleBoth {
		return said + ", so it stays off.", nil
	}
	return said + ".", nil
}
