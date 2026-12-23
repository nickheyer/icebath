package doctor

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	tools *tools.Tools
}

// Register registers tool readiness, search, toolset, and schema doctor checks.
func Register(host *doctor.Doctor, t *tools.Tools) {
	host.Register(checks{tools: t})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "tools.ready", Title: "Tools", Area: doctor.AreaTools, Order: 10, Run: c.ready},
		{Name: "tools.search", Title: "Tool search", Area: doctor.AreaTools, Order: 11, Run: c.search},
		{Name: "tools.toolsets", Title: "Toolsets", Area: doctor.AreaTools, Order: 12, Run: c.toolsets},
		{Name: "tools.schemas", Title: "Tool schemas", Area: doctor.AreaTools, Order: 13, Run: c.schemas}}
}

// schemas reports tools with invalid JSON schemas.
func (c checks) schemas(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, unfit := range c.tools.Unfit(cfg) {
		fix := "Report the invalid JSON schema to the tool author."
		if unfit.Def.MCP != "" {
			fix = "Report the invalid input schema to the " + unfit.Def.MCP + " MCP server author."
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: unfit.Def.Label() + " has an invalid schema, so the agent " +
			"cannot see its arguments", Detail: unfit.Why, Key: "unfit:" + unfit.Def.Name, Fix: fix + " Or disable the tool in /tools.",
			Repair: func(context.Context) (string, error) {
				turned, err := c.tools.Turn(cfg, []string{unfit.Def.Name}, false)
				return turned.Said, err
			}})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "All tool schemas are valid"})
	}
	return out, nil
}

// toolsets reports cyclic toolsets, unknown members, name collisions, and per-place toolset problems.
func (c checks) toolsets(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	sets := c.tools.Sets(cfg)
	own := where(cfg, toolsconfig.Toolsets)
	var out []doctor.Finding
	for _, set := range sets.List() {
		if set.Cycle != "" {
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Toolset " + set.Name + " contains a cycle and was ignored",
				Detail: strings.TrimSuffix(set.Cycle, "."), Key: "cycle:" + set.Name,
				Fix: "Remove " + set.Name + " from its member toolsets in " + own + "."})
		}
		for _, member := range set.Missing {
			out = append(out, c.missing(cfg, sets, set, member, own))
		}
	}
	for _, problem := range sets.Problems() {
		if strings.HasPrefix(problem, "Your toolset ") {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: strings.TrimSuffix(problem, "."), Key: "clash:" + problem,
				Fix: "Give your toolset another name in " + own + "."})
		}
	}
	for _, problem := range c.tools.PlaceProblems(cfg) {
		found := doctor.Finding{Status: doctor.Warn, Text: strings.TrimSuffix(problem.Said, "."), Key: problem.Key, Fix: problem.Fix}
		// A problem whose fix could turn a tool on is left to the person, so /doctor fix never applies it.
		if problem.Repairable() {
			found.Repair = func(context.Context) (string, error) {
				return c.tools.Repair(cfg, problem)
			}
		}
		out = append(out, found)
	}
	out = append(out, c.partial(cfg, sets)...)
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "All toolsets and places are valid"})
	}
	return out, nil
}

// partial warns about each enabled toolset the disabled tools list cuts some, but not all, tools from: the toolset then runs with
// only part of what it promises, which is easy to miss when the cut was made for another toolset that shares the tool.
func (c checks) partial(cfg *config.Config, sets *tools.Sets) []doctor.Finding {
	off := map[string]bool{}
	for _, name := range cfg.GetStringSlice(toolsconfig.Disabled) {
		off[name] = true
	}
	if len(off) == 0 {
		return nil
	}
	disabled := where(cfg, toolsconfig.Disabled)
	var out []doctor.Finding
	for _, set := range sets.List() {
		if set.Off || len(set.Members) > 0 || len(set.Tools) == 0 {
			continue
		}
		var cut []string
		for _, name := range slices.Sorted(maps.Keys(set.Tools)) {
			if off[name] {
				cut = append(cut, name)
			}
		}
		if len(cut) == 0 || len(cut) == len(set.Tools) {
			continue
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Toolset " + set.Name + " is partly disabled",
			Detail: strings.Join(cut, ", ") + " removed by " + disabled, Key: "partial:" + set.Name,
			Fix: "Remove " + strs.And(cut) + " from " + disabled + ", or run /tools enable " + strings.Join(cut, " ") + ".",
			Repair: func(context.Context) (string, error) {
				turned, err := c.tools.Turn(cfg, cut, true)
				return turned.Said, err
			}})
	}
	return out
}

// where names the setting key in the words /settings uses: its title, its section and /settings.
func where(cfg *config.Config, key string) string {
	section, setting, _ := cfg.Setting(key)
	return cmp.Or(setting.Title, key) + " under " + cmp.Or(section.Title, toolsconfig.Key) + " in /settings"
}

// search checks whether tool search settings match the current catalog size and tool state.
func (c checks) search(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	assembly := c.tools.Catalog(cfg)
	s := assembly.Searching
	switch {
	case assembly.Found == 0:
		return nil, nil
	case s.Enabled == toolsconfig.SearchOff && assembly.Tokens >= assembly.Threshold:
		return []doctor.Finding{{Status: doctor.Note, Text: "Tool search is off; " + strs.Count(assembly.Found, "tool") +
			" eligible tools are sent in every request", Detail: "about " + strs.Count(assembly.Tokens, "token"), Key: "off",
			Fix: "Set Mode to Automatic under Tool search in /settings to load rarely used tools on demand.",
			Repair: func(context.Context) (string, error) {
				return "Set Mode under Tool search to Automatic.", cfg.Set(toolsconfig.SearchEnabled, toolsconfig.SearchAuto)
			}}}, nil
	case assembly.Muted:
		return []doctor.Finding{{Status: doctor.Warn, Text: "Tool search tools are disabled, so tool search is inactive",
			Key: "tools", Fix: "Enable the Tool search tools in /tools, or set Mode to Never under Tool search in /settings.",
			Repair: func(context.Context) (string, error) {
				turned, err := c.tools.Turn(cfg, []string{"Tool search"}, true)
				return turned.Said, err
			}}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Tool search configuration is consistent"}}, nil
}

// ready reports enabled tools that fail readiness checks and unknown disabled tool names.
func (c checks) ready(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	disabled := cfg.GetStringSlice(toolsconfig.Disabled)
	var defs []tools.Def
	for _, def := range c.tools.Tools() {
		if def.Schema != nil && def.Handler != nil && def.Check != nil && !slices.Contains(disabled, def.Name) &&
			(def.Profile == "" || def.Profile == cfg.Profile()) {
			defs = append(defs, def)
		}
	}
	env := (&tools.Env{Config: cfg}).Fresh()
	can := make([]bool, len(defs))
	var group sync.WaitGroup
	for i, def := range defs {
		group.Go(func() {
			// Treat checks that require an active session as ready.
			defer func() {
				if recover() != nil {
					can[i] = true
				}
			}()
			can[i] = def.Check(env)
		})
	}
	group.Wait()
	// Group blocked tool labels by their missing requirement.
	lacking := map[string][]string{}
	var order []string
	for i, def := range defs {
		if can[i] {
			continue
		}
		why := "Missing a required dependency."
		if def.Lacks != nil {
			why = strs.Filled(strs.Full(def.Lacks(env)), why)
		}
		if _, seen := lacking[why]; !seen {
			order = append(order, why)
		}
		lacking[why] = append(lacking[why], def.Label())
	}
	var out []doctor.Finding
	for _, why := range order {
		titles := lacking[why]
		them := "them"
		if len(titles) == 1 {
			them = "it"
		}
		out = append(out, doctor.Finding{Status: doctor.Note, Text: strs.And(titles) + " cannot run", Detail: strings.TrimSuffix(why, "."),
			Key: "lacks:" + strings.Join(titles, ","), Fix: why + " Or disable " + them + " in /tools."})
	}
	if found, ok := c.held(cfg); ok {
		out = append(out, found)
	}
	known := map[string]bool{}
	for _, def := range c.tools.Tools() {
		known[def.Name] = true
	}
	// A name listed twice is one finding, under one key.
	for _, name := range strs.Unique(disabled) {
		if known[name] {
			continue
		}
		if meant := spelled(cfg, toolsconfig.Disabled, name); meant != "" {
			out = append(out, respelling(cfg, toolsconfig.Disabled, name, meant, "Disabled tools list writes "+meant+" as "+name+
				", so "+meant+" is still turned on", func(names []string) error { return tools.Keep(cfg, names) }))
			continue
		}
		// A tool of an MCP server or an extension is listed only while it runs, so a name of one that is configured or installed but
		// not running may still be one the person turned off. Taking it off the list would turn that tool on once its server runs, which
		// /doctor fix must never do, so that finding offers no repair. Any other unknown name names nothing and is taken off: the list
		// names tools only, so the toolset of a server that is away names nothing here either.
		if c.tools.Absent(cfg, name, false) {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: "Disabled tools list includes " + name + ", which no running tool has",
				Detail: "it may belong to an MCP server or an extension that is not running or does not offer it now, and stays off when it " +
					"does", Key: "unknown:" + name, Fix: "If " + name + " is a mistake, remove it from " + where(cfg, toolsconfig.Disabled) + "."})
			continue
		}
		out = append(out, unlisting(cfg, toolsconfig.Disabled, name, "Disabled tools list includes unknown tool "+name, "disabled tools",
			func(names []string) error { return tools.Keep(cfg, names) }))
	}
	// The debug logs list names tools and toolsets, wildcards among them, as the toolsets of the profile resolve them.
	sets := c.tools.Sets(cfg)
	for _, name := range strs.Unique(cfg.GetStringSlice(toolsconfig.Debug)) {
		switch meant := spelled(cfg, toolsconfig.Debug, name); {
		case sets.Known(name) && name == strings.TrimSpace(name):
		case meant != "":
			out = append(out, respelling(cfg, toolsconfig.Debug, name, meant, "Debug logs list "+meant+" as "+name+", so its calls are "+
				"not recorded", func(names []string) error { return cfg.Set(toolsconfig.Debug, names) }))
		case c.tools.Absent(cfg, name, true):
			// Taking it off the list would stop recording its calls once its server or extension runs.
			out = append(out, doctor.Finding{Status: doctor.Note, Key: "unknown:" + toolsconfig.Debug + ":" + name,
				Text:   "Debug logs list " + name + ", which no running tool or toolset has",
				Detail: "it may belong to an MCP server or an extension that is not running, whose calls are recorded when it runs",
				Fix:    "If " + name + " is a mistake, remove it from " + where(cfg, toolsconfig.Debug) + "."})
		default:
			out = append(out, unlisting(cfg, toolsconfig.Debug, name, "Debug logs list unknown tool or toolset "+name, "debug logs",
				func(names []string) error { return cfg.Set(toolsconfig.Debug, names) }))
		}
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "All enabled tools are ready"})
	}
	return out, nil
}

// spelled returns the name the setting at key lists that name matches but for letter case and surrounding space, or "" when name is
// listed as written or matches none. Readers compare names exactly, so such a name, written into the file by hand, names nothing.
func spelled(cfg *config.Config, key, name string) string {
	_, setting, ok := cfg.Setting(key)
	if !ok || setting.Names == nil {
		return ""
	}
	options := setting.Names()
	if slices.ContainsFunc(options, func(option config.Option) bool { return option.Value == name }) {
		return ""
	}
	trimmed := strings.TrimSpace(name)
	for _, option := range options {
		if strings.EqualFold(option.Value, trimmed) {
			return option.Value
		}
	}
	return ""
}

// respelling reports name in the list at key as the name meant it to be. Its repair writes the list as written, with each item that is
// name itself written as meant through keep, so a ${NAME} reference in the list stays a reference. A name that only a reference's
// variable holds is the variable's to change, so that finding has no repair.
func respelling(cfg *config.Config, key, name, meant, text string, keep func(names []string) error) doctor.Finding {
	found := doctor.Finding{Status: doctor.Warn, Text: text, Key: "spelled:" + key + ":" + name}
	if _, typed := writtenAs(cfg, key, name, meant); !typed {
		found.Fix = "A variable the list in " + where(cfg, key) + " refers to holds " + name + ". Set it to " + meant + " instead."
		return found
	}
	found.Fix = "Write " + meant + " in place of " + name + " in " + where(cfg, key) + ", or let /doctor do it."
	found.Repair = func(context.Context) (string, error) {
		items, typed := writtenAs(cfg, key, name, meant)
		if !typed {
			return "", errors.New(where(cfg, key) + " no longer lists " + name + " as written, so nothing was changed.")
		}
		return "Wrote " + name + " as " + meant + " in " + where(cfg, key) + ".", keep(items)
	}
	return found
}

// unlisting reports a name in the list at key, the disabled tools or the debug logs, that nothing listed has and no MCP server or
// extension that is away could provide, with a repair that takes it off the list as written through keep, keeping every ${NAME}
// reference. A name only a reference's variable holds is the variable's to change, so that finding has no repair. noun names the list in
// what the repair says.
func unlisting(cfg *config.Config, key, name, text, noun string, keep func(names []string) error) doctor.Finding {
	found := doctor.Finding{Status: doctor.Note, Text: text, Key: "unknown:" + name}
	if key != toolsconfig.Disabled {
		found.Key = "unknown:" + key + ":" + name
	}
	if _, typed := writtenAs(cfg, key, name, ""); !typed {
		found.Fix = "A variable the list in " + where(cfg, key) + " refers to holds " + name + ". Take it out of that variable."
		return found
	}
	found.Repair = func(context.Context) (string, error) {
		items, typed := writtenAs(cfg, key, name, "")
		if !typed {
			return "", errors.New(where(cfg, key) + " no longer lists " + name + " as written, so nothing was changed.")
		}
		return "Removed " + name + " from " + noun + ".", keep(items)
	}
	return found
}

// writtenAs returns the items of the list at key as written, each one that is name itself written as meant, or left out when meant is
// empty, and whether any was (tools.Rewritten). A ${NAME} reference is kept as written, whatever its variable holds.
func writtenAs(cfg *config.Config, key, name, meant string) ([]string, bool) {
	return tools.Rewritten(cfg, key, name, meant)
}

// missing reports member, which no listed toolset or tool has, in toolset set. In a toolset of the person's own, a member written in
// another letter case than a listed toolset or tool is written as that one, and a member that names nothing is taken out, as written,
// keeping ${NAME} references. A member that may be a toolset or tool of an MCP server or an extension that is away is kept: taking it
// out would take its tools out of the toolset once that runs, which turns them on in a place that turns the toolset off and takes them
// away from one that turns it on. A member only a reference's variable holds is the variable's to change, and a toolset that is not the
// person's own is the code's that declares it, so neither has a repair. own says where the person's toolsets are set.
func (c checks) missing(cfg *config.Config, sets *tools.Sets, set tools.Set, member, own string) doctor.Finding {
	key := toolsconfig.Toolsets + "." + set.Name + "." + toolsconfig.SetMembers
	found := doctor.Finding{Status: doctor.Warn, Text: "Toolset " + set.Name + " references unknown member " + member,
		Key: "missing:" + set.Name + ":" + member, Fix: "Replace or remove " + member + " from " + set.Name + " in " + own + "."}
	meant := sets.Spelled(member)
	_, typed := writtenAs(cfg, key, member, meant)
	switch {
	case meant != "":
		found.Text = "Toolset " + set.Name + " writes " + meant + " as " + member + ", so it does not hold " + meant
		found.Fix = "Write " + meant + " in place of " + member + " in " + set.Name + " in " + own + "."
		if !set.Own {
			return found
		}
		if !typed {
			found.Fix = "A variable the members of " + set.Name + " in " + own + " refer to holds " + member + ". Set it to " + meant + " instead."
			return found
		}
		found.Fix = strings.TrimSuffix(found.Fix, ".") + ", or let /doctor do it."
	case c.tools.Absent(cfg, member, true):
		found.Status, found.Text = doctor.Note, "Toolset "+set.Name+" references "+member+", which no running toolset or tool has"
		found.Detail = "it may belong to an MCP server or an extension that is not running, whose tools the toolset holds when it runs"
		found.Fix = "If " + member + " is a mistake, remove it from " + set.Name + " in " + own + "."
		return found
	case !set.Own:
		return found
	case !typed:
		found.Fix = "A variable the members of " + set.Name + " in " + own + " refer to holds " + member + ". Change that variable."
		return found
	}
	found.Repair = func(context.Context) (string, error) {
		items, typed := writtenAs(cfg, key, member, meant)
		if !typed {
			return "", errors.New(set.Name + " in " + own + " no longer lists " + member + " as written, so nothing was changed.")
		}
		kept := make([]any, len(items))
		for i, item := range items {
			kept[i] = item
		}
		if err := cfg.Set(key, kept); err != nil {
			return "", err
		}
		if meant != "" {
			return "Wrote " + member + " as " + meant + " in " + set.Name + ".", nil
		}
		return "Removed " + member + " from " + set.Name + ".", nil
	}
	return found
}

// held reports enabled code-execution tools withheld because command execution is unavailable.
func (c checks) held(cfg *config.Config) (doctor.Finding, bool) {
	held, why := c.tools.Withheld(cfg)
	if len(held) == 0 {
		return doctor.Finding{}, false
	}
	titles, names := make([]string, len(held)), make([]string, len(held))
	for i, def := range held {
		titles[i], names[i] = def.Label(), def.Name
	}
	verb, them := " is", "it"
	if len(held) > 1 {
		verb, them = " are", "them"
	}
	fix := "Disable " + them + " in /tools."
	switch {
	case why.Group == "":
	case why.Lacks != "":
		fix = "Configure " + why.Group + " so it can run: " + strs.Full(why.Lacks) + " Or " + strs.Lower(fix)
	default:
		fix = "Enable " + why.Group + " in /tools to use " + them + ", or " + strs.Lower(fix)
	}
	finding := doctor.Finding{Status: doctor.Note, Text: strs.And(titles) + verb + " withheld because " + why.Said(), Fix: fix,
		Detail: "code-execution tools require an available command-execution tool", Key: "held:" + strings.Join(names, ",")}
	finding.Repair = func(context.Context) (string, error) {
		turned, err := c.tools.Turn(cfg, names, false)
		return turned.Said, err
	}
	return finding, true
}
