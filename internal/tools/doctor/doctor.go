package doctor

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
			found := doctor.Finding{Status: doctor.Warn, Text: "Toolset " + set.Name + " references unknown member " + member,
				Key: "missing:" + set.Name + ":" + member,
				Fix: "Replace or remove " + member + " from " + set.Name + " in " + own + "."}
			if set.Own {
				found.Repair = func(context.Context) (string, error) {
					key := toolsconfig.Toolsets + "." + set.Name + "." + toolsconfig.SetMembers
					kept := slices.DeleteFunc(slices.Clone(cfg.GetStringSlice(key)), func(n string) bool { return n == member })
					return "Removed " + member + " from " + set.Name + ".", cfg.Set(key, kept)
				}
			}
			out = append(out, found)
		}
	}
	for _, problem := range sets.Problems() {
		if strings.HasPrefix(problem, "Your toolset ") {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: strings.TrimSuffix(problem, "."), Key: "clash:" + problem,
				Fix: "Give your toolset another name in " + own + "."})
		}
	}
	for _, problem := range c.tools.PlaceProblems(cfg) {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: strings.TrimSuffix(problem.Said, "."), Key: problem.Key, Fix: problem.Fix,
			Repair: func(context.Context) (string, error) {
				return c.tools.Repair(cfg, problem)
			}})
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

// where returns the settings UI path for key.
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
	for _, name := range disabled {
		if !known[name] {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: "Disabled tools list includes unknown tool " + name,
				Key: "unknown:" + name, Repair: func(context.Context) (string, error) {
					kept := slices.DeleteFunc(slices.Clone(cfg.GetStringSlice(toolsconfig.Disabled)), func(n string) bool { return n == name })
					return "Removed " + name + " from disabled tools.", cfg.Set(toolsconfig.Disabled, kept)
				}})
		}
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "All enabled tools are ready"})
	}
	return out, nil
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
