package tools

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/diff"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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
	// away reports that the unknown name, or a name the place left with no tools takes tools from, may belong to an MCP server or an
	// extension that is configured or installed but not listing its tools now (Tools.Absent), or that the place takes in every loose
	// toolset while something that lists toolsets once it runs is away.
	away bool
	// held reports that the name is in the field only through a ${NAME} reference written there, so the variable is what to change.
	held bool
	// meant is the listed toolset or tool the unknown name matches but for letter case and surrounding space, which Repair writes in its
	// place: every reader compares names exactly, so the name as written matches nothing.
	meant string
}

// Repairable reports whether Repair may apply the problem's fix unattended. A name of an MCP server or an extension that is configured
// or installed but not running (Tools.Absent) names tools that are listed only while it runs, so no fix changes a place because of such
// a name: taking a name the place turns off off the list turns that tool on there once it runs, taking a name it turns on off the list
// takes those tools away from it then, and putting the shipped base toolset in place of the one the place bases itself on, or resetting
// a place that has no tools only while that server or extension is away, turns on every tool of the shipped toolsets there. A name only a
// ${NAME} reference holds is the variable's to change. A name nothing configured or installed could provide is a mistake that names
// nothing, and Repair fixes it as for any other problem; one written in another letter case is written as the name it matches.
func (p PlaceProblem) Repairable() bool {
	return !p.away && !p.held
}

// away reports whether the place, which has no tools now, may gain tools once an MCP server or an extension that is away runs: it bases
// itself on, adds, or turns on a name no listed tool or toolset has that may belong to one, or a toolset that holds such a name however
// deep, or a wildcard; or it takes in every loose toolset and does not turn off a toolset of one that is away.
func (v placeView) away(sets *Sets, gone *absence) bool {
	seen := map[string]bool{}
	gains := func(name string) bool { return sets.awayIn(name, gone, seen) }
	if gains(cmp.Or(v.made.base, v.bundle.Toolset)) || slices.ContainsFunc(v.bundle.Adds, gains) ||
		slices.ContainsFunc(v.made.on, func(name string) bool { return !slices.Contains(v.made.off, name) && gains(name) }) {
		return true
	}
	dropped := append(slices.Clone(v.bundle.Leaves), v.made.off...)
	if !v.bundle.Open || slices.Contains(dropped, Every) || slices.Contains(dropped, everyOne) {
		return false
	}
	asleep, unnamed := gone.asleep()
	return unnamed || slices.ContainsFunc(asleep, func(set string) bool { return !slices.Contains(dropped, set) })
}

// awayIn reports whether name, or a member a toolset of that name holds however deep, names no listed tool or toolset and may belong to
// an MCP server or an extension that is away, or is a wildcard, which takes in every toolset such a one lists once it runs. seen keeps a
// toolset that holds itself from being walked twice.
func (s *Sets) awayIn(name string, gone *absence, seen map[string]bool) bool {
	if name == "" || seen[name] {
		return false
	}
	seen[name] = true
	switch {
	case name == Every || name == everyOne:
		asleep, unnamed := gone.asleep()
		return unnamed || len(asleep) > 0
	case !s.names(name):
		return gone.absent(name)
	}
	at := s.byName[name]
	return at != nil && slices.ContainsFunc(at.Members, func(member string) bool { return s.awayIn(member, gone, seen) })
}

// known returns the names of every listed toolset and tool.
func (s *Sets) known() []string {
	return strs.Unique(append(slices.Clone(s.order), slices.Sorted(maps.Keys(s.tools))...))
}

// Spelled returns the listed toolset or tool that name matches but for letter case and surrounding space, or "" when none does or name
// is listed as written.
func (s *Sets) Spelled(name string) string {
	if s.names(name) {
		return ""
	}
	return spelledAs(name, s.known())
}

// spelledAs returns the name among known that name matches but for letter case and surrounding space, or "" when none does.
func spelledAs(name string, known []string) string {
	trimmed := strings.TrimSpace(name)
	for _, option := range known {
		if strings.EqualFold(option, trimmed) {
			return option
		}
	}
	return ""
}

// Rewritten returns the items of the list of names at key, a setting or a field of a table entry, as written, each one that is name itself
// written as meant, or left out when meant is empty, and whether any was. A ${NAME} reference is kept as written whatever its variable
// holds, since a name only a variable holds is the variable's to change, and an item that is not a name is left out, as reading the list
// leaves it out.
func Rewritten(cfg *config.Config, key, name, meant string) ([]string, bool) {
	var items []any
	switch held := cfg.Written(key).(type) {
	case []any:
		items = held
	case []string:
		for _, item := range held {
			items = append(items, item)
		}
	case string:
		if _, setting, ok := cfg.Setting(key); ok {
			items, _ = setting.Listed(held)
		}
	}
	hasMeant := false
	if meant != "" {
		for _, item := range items {
			if s, ok := item.(string); ok && !config.Referencing(s) && strings.TrimSpace(s) == meant {
				hasMeant = true
				break
			}
		}
	}
	out := make([]string, 0, len(items))
	typed := false
	for _, item := range items {
		var text string
		switch held := item.(type) {
		case string:
			text = held
		case map[string]any, []any, nil:
			continue
		default:
			text = fmt.Sprint(held)
		}
		if !config.Referencing(text) && strings.TrimSpace(text) == strings.TrimSpace(name) {
			typed = true
			if meant == "" || hasMeant {
				continue
			}
			text, hasMeant = meant, true
		}
		out = append(out, text)
	}
	return out, typed
}

// placeKey returns the settings key of field in the place entry of surface.
func placeKey(surface, field string) string {
	return toolsconfig.Places + "." + surface + "." + field
}

// writtenIn reports whether name is written in field of the place entry of surface as itself, not only through a ${NAME} reference.
func writtenIn(cfg *config.Config, surface, field, name string) bool {
	if field == toolsconfig.PlaceBase {
		written, _ := cfg.Written(placeKey(surface, field)).(string)
		return !config.Referencing(written) && strings.TrimSpace(written) == strings.TrimSpace(name)
	}
	_, typed := Rewritten(cfg, placeKey(surface, field), name, "")
	return typed
}

// othersWritten reports whether the place entry of surface holds anything written but field, so writing field empty keeps the entry.
func othersWritten(cfg *config.Config, surface, field string) bool {
	entry, _ := cfg.Written(toolsconfig.Places + "." + surface).(map[string]any)
	for key, value := range entry {
		if key == field {
			continue
		}
		switch held := value.(type) {
		case nil:
		case string:
			if strings.TrimSpace(held) != "" {
				return true
			}
		case []any:
			if len(held) > 0 {
				return true
			}
		case []string:
			if len(held) > 0 {
				return true
			}
		default:
			return true
		}
	}
	return false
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
	known := sets.known()
	gone := t.absence(cfg)
	var out []PlaceProblem
	bare, away := 0, false
	for _, view := range views {
		out = append(out, view.problems(cfg, sets, known, runs, gone)...)
		if empty, ok := view.bare(); ok {
			if empty.away = view.away(sets, gone); empty.away {
				empty.Fix = awayFix + strs.Lower(empty.Fix)
			}
			out = append(out, empty)
			bare++
			away = away || empty.away
		}
	}
	if len(places) > 1 && bare == len(places) {
		out = slices.DeleteFunc(out, func(p PlaceProblem) bool { return p.trouble == troubleBare })
		every := PlaceProblem{Said: "No tools are enabled in any place.", Fix: "Enable toolsets with /tools place <place> enable <toolset>, " +
			"or reset all places to defaults.", Key: "empty", trouble: troubleEveryBare, away: away}
		if away {
			every.Fix = awayFix + strs.Lower(every.Fix)
		}
		out = append(out, every)
	}
	return out
}

// awayFix opens the fix of a place left with no tools that may gain tools once an MCP server or an extension that is not running runs,
// which /doctor fix therefore does not reset.
const awayFix = "It may get tools from an MCP server or an extension that is not running once that runs. If not, "

// problems returns configuration errors for a single surface's base, enabled, and disabled entries. gone tells a name that may belong to
// an MCP server or an extension that is not listing its tools now (Tools.Absent).
func (v placeView) problems(cfg *config.Config, sets *Sets, known []string, runs map[string]bool, gone *absence) []PlaceProblem {
	title, surface := v.bundle.Title, v.bundle.Surface
	var out []PlaceProblem
	// Build an unknown-name problem. A name written in another letter case than a listed toolset or tool is written as that one; any
	// other gets a close-match suggestion when available. A name of a server or an extension that is away opens the fix with what away
	// says, and a name only a variable holds names the variable: both are left to the person (Repairable).
	unknown := func(field, name, said, away, fix, meant string) {
		problem := PlaceProblem{Place: v.bundle, Name: name, Said: said, Key: "unknown:" + surface + ":" + field + ":" + name, trouble: troubleUnknown,
			field: field, held: !writtenIn(cfg, surface, field, name)}
		where := placeSetting(cfg, field, title)
		if problem.meant = spelledAs(name, known); problem.meant != "" {
			problem.Fix = "Write " + problem.meant + " in place of " + name + " in " + where + ", or let /doctor do it."
			if problem.held {
				problem.Fix = "A variable " + where + " refers to holds " + name + ". Set it to " + problem.meant + " instead."
			}
			out = append(out, problem)
			return
		}
		if like := diff.Close(name, known, 1, 0.6); len(like) > 0 {
			meant = like[0]
		}
		switch problem.away = gone.absent(name); {
		case problem.away:
			fix = away + " If not, " + strs.Lower(fix)
		case problem.held:
			fix = "A variable " + where + " refers to holds " + name + ". Change that variable."
		}
		if meant != "" {
			fix = "Did you mean " + meant + "? " + fix
		}
		problem.Fix = fix
		out = append(out, problem)
	}
	// Describe why a configured toolset or tool is unavailable on this surface.
	unseen := func(name string) string {
		if _, set := sets.byName[name]; set {
			return "none of its tools are available there."
		}
		return "that tool is never available there."
	}
	unoffered := func(field, name, said, fix string) {
		problem := PlaceProblem{Place: v.bundle, Name: name, Said: said, Fix: fix, Key: "unoffered:" + surface + ":" + field + ":" + name,
			trouble: troubleUnoffered, field: field, held: !writtenIn(cfg, surface, field, name)}
		if problem.held {
			problem.Fix = "A variable " + placeSetting(cfg, field, title) + " refers to holds " + name + ". Change that variable."
		}
		out = append(out, problem)
	}
	if base := v.made.base; base != "" && base != v.bundle.Toolset {
		switch {
		case !sets.names(base):
			// Fall back to the surface's default toolset as the primary suggestion if valid.
			shipped := ""
			if sets.names(v.bundle.Toolset) {
				shipped = v.bundle.Toolset
			}
			unknown(toolsconfig.PlaceBase, base, title+" uses base toolset "+base+", which is not a known toolset or tool.", "It may be the "+
				"toolset of an MCP server or an extension that is not running, which "+title+" uses when it runs.", "Choose a valid base toolset "+
				"for "+title+" with /tools place "+surface+" base <toolset>, or reset it to defaults.", shipped)
		case v.never(base, runs):
			unoffered(toolsconfig.PlaceBase, base, title+" uses base toolset "+base+", but "+unseen(base), "Choose another base toolset for "+title+
				" with /tools place "+surface+" base <toolset>, or reset it to defaults.")
		}
	}
	for _, name := range strs.Unique(v.made.on) {
		switch {
		case !sets.names(name):
			unknown(toolsconfig.PlaceOn, name, name+" is enabled for "+title+", but it is not a known toolset or tool.", "It may be a toolset "+
				"or tool of an MCP server or an extension that is not running, which "+title+" has when it runs.", "Remove "+name+" from "+
				placeSetting(cfg, toolsconfig.PlaceOn, title)+", or reset the place to defaults with /tools place "+surface+" reset.", "")
		case slices.Contains(v.made.off, name):
			// Repair takes the name off the turned on list as written there, which a name only a variable holds is not.
			out = append(out, PlaceProblem{Place: v.bundle, Name: name, Said: name + " is both enabled and disabled for " + title +
				", so it remains disabled.", Fix: "Remove it from " + placeSetting(cfg, toolsconfig.PlaceOn, title) + " or from " +
				placeField(cfg, toolsconfig.PlaceOff) + ".", Key: "both:" + surface + ":" + name, trouble: troubleBoth,
				field: toolsconfig.PlaceOn, held: !writtenIn(cfg, surface, toolsconfig.PlaceOn, name)})
		case v.never(name, runs):
			unoffered(toolsconfig.PlaceOn, name, name+" is enabled for "+title+", but "+unseen(name), "Disable "+name+" for "+title+
				" with /tools place "+surface+" disable "+name+".")
		}
	}
	for _, name := range strs.Unique(v.made.off) {
		if !sets.names(name) {
			unknown(toolsconfig.PlaceOff, name, name+" is disabled for "+title+", but it is not a known toolset or tool.", "It may be a tool of "+
				"an MCP server or an extension that is not running, which stays off here when it runs.", "Remove "+name+" from "+
				placeSetting(cfg, toolsconfig.PlaceOff, title)+", or reset the place to defaults with /tools place "+surface+" reset.", "")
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
		" with /tools place " + v.bundle.Surface + " enable <toolset>, or reset it to defaults.", Key: "empty:" + v.bundle.Surface,
		trouble: troubleBare}, true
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
	case problem.trouble == troubleEveryBare && problem.away:
		return "", errors.New("Every place stays as it is: one names a toolset or tool that may belong to an MCP server or an extension " +
			"that is not running, and resetting the places would turn on every tool of their shipped toolsets in its place. Enable " +
			"toolsets yourself if it is a mistake.")
	case problem.trouble == troubleEveryBare:
		if err := cfg.Set(toolsconfig.Places, nil); err != nil {
			return "", err
		}
		return "Reset all places to their default toolsets.", nil
	case problem.trouble == troubleBare && problem.away:
		return "", errors.New(problem.Place.Title + " stays as it is: it names a toolset or tool that may belong to an MCP server or an " +
			"extension that is not running, and resetting it would turn on every tool of its shipped toolsets in its place. Enable " +
			"toolsets for it yourself if it is a mistake.")
	case problem.trouble == troubleBare:
		return t.Arrange(cfg, surface, Arrangement{Reset: true})
	case problem.trouble == 0 || surface == "" || problem.Name == "":
		return "", errors.New("Invalid place problem: missing surface or tool name.")
	case problem.held:
		return "", errors.New(problem.Place.Title + " keeps " + problem.Name + " in " + placeField(cfg, problem.field) + ": only a variable the " +
			"setting refers to holds it, so change that variable.")
	case problem.away && problem.field == toolsconfig.PlaceBase:
		return "", errors.New(problem.Place.Title + " keeps base toolset " + problem.Name + ": it may be the toolset of an MCP server or an " +
			"extension that is not running, and putting the shipped toolset in its place would turn on every tool of that toolset there. " +
			"Choose another base toolset yourself if it is a mistake.")
	case problem.away && problem.field == toolsconfig.PlaceOn:
		return "", errors.New(problem.Name + " stays turned on for " + problem.Place.Title + ": it may be a toolset or tool of an MCP server " +
			"or an extension that is not running, which taking it off the list would take away from there once it runs. Remove it yourself " +
			"if it is a mistake.")
	case problem.away:
		return "", errors.New(problem.Name + " stays turned off for " + problem.Place.Title + ": it may be a tool of an MCP server or an " +
			"extension that is not running, which taking it off the list would turn on there once it runs. Remove it yourself if it is a mistake.")
	}
	// Each repair writes only the field it changes, as written, so ${NAME} references in the place entry stay references; a field left
	// empty is removed, and so is the entry once nothing else is written in it.
	key := toolsconfig.Places + "." + surface
	write := func(value any) error {
		switch {
		case value != nil:
			return cfg.Set(placeKey(surface, problem.field), value)
		case othersWritten(cfg, surface, problem.field):
			return cfg.Set(placeKey(surface, problem.field), nil)
		}
		return cfg.Set(key, nil)
	}
	if problem.field == toolsconfig.PlaceBase {
		if !writtenIn(cfg, surface, problem.field, problem.Name) {
			return "", errors.New(problem.Place.Title + " no longer uses base toolset " + problem.Name + " as written, so nothing was changed.")
		}
		if problem.meant != "" {
			if err := write(problem.meant); err != nil {
				return "", err
			}
			return problem.Place.Title + " now uses base toolset " + problem.meant + ".", nil
		}
		if err := write(nil); err != nil {
			return "", err
		}
		return problem.Place.Title + " now uses its default toolset, " + problem.Place.Toolset + ".", nil
	}
	if problem.field != toolsconfig.PlaceOn && problem.field != toolsconfig.PlaceOff {
		return "", errors.New("Invalid place problem: unknown field.")
	}
	items, typed := Rewritten(cfg, placeKey(surface, problem.field), problem.Name, problem.meant)
	if !typed {
		return "", errors.New(placeField(cfg, problem.field) + " for " + problem.Place.Title + " no longer lists " + problem.Name +
			" as written, so nothing was changed.")
	}
	var value any
	if len(items) > 0 {
		value = anyList(items)
	}
	if err := write(value); err != nil {
		return "", err
	}
	if problem.meant != "" {
		return "Wrote " + problem.Name + " as " + problem.meant + " in " + placeField(cfg, problem.field) + " for " + problem.Place.Title + ".", nil
	}
	said := "Removed " + problem.Name + " from " + placeField(cfg, problem.field) + " for " + problem.Place.Title
	if problem.trouble == troubleBoth {
		return said + ", leaving it disabled.", nil
	}
	return said + ".", nil
}
