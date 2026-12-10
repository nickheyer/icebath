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

// placeTrouble classifies a configuration problem for a surface's tool selection.
type placeTrouble int

const (
	// Configured name does not match any known toolset or tool.
	troubleUnknown placeTrouble = iota + 1
	// Configured base or enabled entry can run elsewhere but is never offered on this surface.
	troubleUnoffered
	// Name is listed in both enabled and disabled lists.
	troubleBoth
	// Surface ends up with no available tools.
	troubleBare
	// Every configured surface ends up with no available tools.
	troubleEveryBare
)

// PlaceProblem describes a tool configuration error for a surface (or all surfaces when Place is zero).
type PlaceProblem struct {
	// Affected surface bundle (zero when no tools are enabled across any surface).
	Place Bundle
	// Offending config entry name (empty when reporting missing tools).
	Name string
	// Problem description and remediation guidance.
	Said, Fix string
	// Stable identifier across checks (e.g., "unknown:telegram:on:webb").
	Key string
	// Classification and config field containing the offending entry.
	trouble placeTrouble
	field   string
}

// placePick caches the resolved tool names for a surface's base or enabled config entry.
type placePick struct {
	field, name string
	tools       []string
}

// placeView captures a surface's configured overrides, resolved selection, and per-tool availability.
type placeView struct {
	bundle  Bundle
	made    choice
	held    Selection
	picks   []placePick
	offered map[string]bool
}

// PlaceProblems validates toolset and tool overrides across all configurable places and returns detected problems in place order.
// Checks unknown names, tools unavailable on the target surface, conflicting on/off entries, and surfaces left with zero tools.
func (t *Tools) PlaceProblems(cfg *config.Config) []PlaceProblem {
	sets := t.Sets(cfg)
	places := t.Places()
	views := make([]placeView, len(places))
	// Deduplicate tools across picks to evaluate global availability once.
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
	// Check whether each tool is enabled and runnable in an unrestricted context before testing surface-specific checks.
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
		out = append(out, PlaceProblem{Said: "No tools are enabled in any place.", Fix: "Enable toolsets on the Tools " +
			"screen under Places, or reset all places to defaults.", Key: "empty", trouble: troubleEveryBare})
	}
	return out
}

// problems returns configuration errors for a single surface's base, enabled, and disabled entries.
func (v placeView) problems(cfg *config.Config, sets *Sets, known []string, runs map[string]bool) []PlaceProblem {
	title, surface := v.bundle.Title, v.bundle.Surface
	var out []PlaceProblem
	// Build an unknown-name problem with a close-match suggestion when available.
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
	// Describe why a configured toolset or tool is unavailable on this surface.
	unseen := func(name string) string {
		if _, set := sets.byName[name]; set {
			return "none of its tools are available there."
		}
		return "that tool is never available there."
	}
	unoffered := func(field, name, said, fix string) {
		out = append(out, PlaceProblem{Place: v.bundle, Name: name, Said: said, Fix: fix, Key: "unoffered:" + surface + ":" + field + ":" + name,
			trouble: troubleUnoffered, field: field})
	}
	if base := v.made.base; base != "" && base != v.bundle.Toolset {
		switch {
		case !sets.names(base):
			// Fall back to the surface's default toolset as the primary suggestion if valid.
			shipped := ""
			if sets.names(v.bundle.Toolset) {
				shipped = v.bundle.Toolset
			}
			unknown(toolsconfig.PlaceBase, base, title+" uses base toolset "+base+", which is not a known toolset or tool.", "Choose a valid base toolset for "+
				title+" on the Tools screen under Places, or reset it to defaults.", shipped)
		case v.never(base, runs):
			unoffered(toolsconfig.PlaceBase, base, title+" uses base toolset "+base+", but "+unseen(base), "Choose another base toolset for "+title+
				" on the Tools screen under Places, or reset it to defaults.")
		}
	}
	for _, name := range strs.Unique(v.made.on) {
		switch {
		case !sets.names(name):
			unknown(toolsconfig.PlaceOn, name, name+" is enabled for "+title+", but it is not a known toolset or tool.", "Remove "+name+" from "+
				placeSetting(cfg, toolsconfig.PlaceOn, title)+", or reset the place to defaults on the Tools screen.", "")
		case slices.Contains(v.made.off, name):
			out = append(out, PlaceProblem{Place: v.bundle, Name: name, Said: name + " is both enabled and disabled for " + title +
				", so it remains disabled.", Fix: "Remove it from " + placeSetting(cfg, toolsconfig.PlaceOn, title) + " or from " +
				placeField(cfg, toolsconfig.PlaceOff) + ".", Key: "both:" + surface + ":" + name, trouble: troubleBoth,
				field: toolsconfig.PlaceOn})
		case v.never(name, runs):
			unoffered(toolsconfig.PlaceOn, name, name+" is enabled for "+title+", but "+unseen(name), "Disable "+name+" for "+title+
				" on the Tools screen under Places.")
		}
	}
	for _, name := range strs.Unique(v.made.off) {
		if !sets.names(name) {
			unknown(toolsconfig.PlaceOff, name, name+" is disabled for "+title+", but it is not a known toolset or tool.", "Remove "+name+" from "+
				placeSetting(cfg, toolsconfig.PlaceOff, title)+", or reset the place to defaults on the Tools screen.", "")
		}
	}
	return out
}

// never reports whether a configured pick resolves to tools that run elsewhere but none that are offered on this surface.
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

// bare reports a problem if the surface ends up with no available tools.
func (v placeView) bare() (PlaceProblem, bool) {
	for tool := range v.held.Tools {
		if shown, asked := v.offered[tool]; !asked || shown {
			return PlaceProblem{}, false
		}
	}
	title := v.bundle.Title
	return PlaceProblem{Place: v.bundle, Said: "No tools are available in " + title + ".", Fix: "Enable toolsets for " + title +
		" on the Tools screen under Places, or reset it to defaults.", Key: "empty:" + v.bundle.Surface, trouble: troubleBare}, true
}

// runsFor reports whether def is usable in env (panicking checks, such as those requiring live session state, are treated as runnable).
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

// placeField returns the configured display title for a place entry field, falling back to field key.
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

// placeSetting formats the user-facing settings path for a surface field using configured section and field titles.
func placeSetting(cfg *config.Config, field, title string) string {
	section, setting, _ := cfg.Setting(toolsconfig.Places)
	return placeField(cfg, field) + " for " + title + ", in " + cmp.Or(setting.Title, toolsconfig.Places) + " under " +
		cmp.Or(section.Title, toolsconfig.Key) + " in /settings"
}

// Problems returns PlaceProblems formatted as "<problem> <fix>" sentences.
func (t *Tools) Problems(cfg *config.Config) []string {
	problems := t.PlaceProblems(cfg)
	out := make([]string, len(problems))
	for i, problem := range problems {
		out[i] = problem.Said + " " + problem.Fix
	}
	return out
}

// Repair applies the automated fix for problem in cfg and returns a summary of the change.
func (t *Tools) Repair(cfg *config.Config, problem PlaceProblem) (string, error) {
	surface := problem.Place.Surface
	switch {
	case problem.trouble == troubleEveryBare:
		if err := cfg.Set(toolsconfig.Places, nil); err != nil {
			return "", err
		}
		return "Reset all places to their default toolsets.", nil
	case problem.trouble == troubleBare:
		return t.Arrange(cfg, surface, Arrangement{Reset: true})
	case problem.trouble == 0 || surface == "" || problem.Name == "":
		return "", errors.New("Invalid place problem: missing surface or tool name.")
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
		return "", errors.New("Invalid place problem: unknown field.")
	}
	// Remove the surface override key completely if no custom overrides remain.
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
	said := "Removed " + problem.Name + " from " + placeField(cfg, problem.field) + " for " + problem.Place.Title
	if problem.trouble == troubleBoth {
		return said + ", leaving it disabled.", nil
	}
	return said + ".", nil
}
