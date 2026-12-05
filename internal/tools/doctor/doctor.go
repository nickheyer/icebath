package doctor

import (
	"context"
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

// Registers the check of the tools the agent may use: those turned on that can't run, and what each lacks
func Register(host *doctor.Doctor, t *tools.Tools) {
	host.Register(checks{tools: t})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "tools.ready", Title: "Tools", Area: doctor.AreaTools, Order: 10, Run: c.ready},
		{Name: "tools.search", Title: "Tool search", Area: doctor.AreaTools, Order: 11, Run: c.search},
		{Name: "tools.toolsets", Title: "Toolsets", Area: doctor.AreaTools, Order: 12, Run: c.toolsets},
		{Name: "tools.schemas", Title: "Tool schemas", Area: doctor.AreaTools, Order: 13, Run: c.schemas}}
}

// Tools whose schema could not be made valid, each told once with why: the model is sent each as an object of any properties, so it
// calls the tool without knowing its arguments
func (c checks) schemas(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, unfit := range c.tools.Unfit(cfg) {
		fix := "Report to the tool's author that its schema is not a valid JSON schema."
		if unfit.Def.MCP != "" {
			fix = "Report to the " + unfit.Def.MCP + " MCP server's author that its tool's input schema is not a valid JSON schema."
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The " + unfit.Def.Label() + " schema can't be made valid, so the agent " +
			"can't see its arguments", Detail: unfit.Why, Key: "unfit:" + unfit.Def.Name, Fix: fix + " Or turn the tool off in /tools.",
			Repair: func(context.Context) (string, error) {
				turned, err := c.tools.Turn(cfg, []string{unfit.Def.Name}, false)
				return turned.Said, err
			}})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Every tool's schema is sent as a valid one"})
	}
	return out, nil
}

// Toolsets that hold themselves, which are refused, and members that name nothing. Places whose changes name nothing, and places whose
// sessions get no tool at all
func (c checks) toolsets(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	sets := c.tools.Sets(cfg)
	var out []doctor.Finding
	for _, set := range sets.List() {
		if set.Cycle != "" {
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The toolset " + set.Name + " includes itself, so it is refused",
				Detail: strings.TrimSuffix(set.Cycle, "."), Key: "cycle:" + set.Name,
				Fix: "Take " + set.Name + " out of the toolsets it is made of, in Own toolsets under Tools in /settings."})
		}
		for _, member := range set.Missing {
			found := doctor.Finding{Status: doctor.Warn, Text: "The toolset " + set.Name + " includes " + member + ", which is not a toolset or tool",
				Key: "missing:" + set.Name + ":" + member,
				Fix: "Replace it with a toolset or a tool, or remove " + member + " from " + set.Name + " in Own toolsets under Tools in /settings."}
			if set.Own {
				found.Repair = func(context.Context) (string, error) {
					key := toolsconfig.Toolsets + "." + set.Name + "." + toolsconfig.SetMembers
					kept := slices.DeleteFunc(slices.Clone(cfg.GetStringSlice(key)), func(n string) bool { return n == member })
					return "Took " + member + " out of " + set.Name + ".", cfg.Set(key, kept)
				}
			}
			out = append(out, found)
		}
	}
	for _, problem := range sets.Problems() {
		if strings.HasPrefix(problem, "Your toolset ") {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: strings.TrimSuffix(problem, "."), Key: "clash:" + problem,
				Fix: "Give your toolset another name in Own toolsets under Tools in /settings."})
		}
	}
	for _, bundle := range c.tools.Places() {
		held := sets.Select(cfg, bundle.Surface, bundle)
		for _, problem := range held.Problems {
			if !strings.HasPrefix(problem, "No toolset or tool is called ") {
				continue
			}
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: bundle.Title + ": " + strings.TrimSuffix(problem, "."),
				Key: "place:" + bundle.Surface + ":" + problem,
				Fix: "Turn it off for " + bundle.Title + " on the Tools screen, under Places, or put the place back as shipped.",
				Repair: func(context.Context) (string, error) {
					return c.tools.Arrange(cfg, bundle.Surface, tools.Arrangement{Reset: true})
				}})
		}
		if len(held.Tools) == 0 {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The agent has no tools in " + bundle.Title, Key: "empty:" + bundle.Surface,
				Fix: "Turn toolsets on for " + bundle.Title + " on the Tools screen, under Places, or put the place back as shipped.",
				Repair: func(context.Context) (string, error) {
					return c.tools.Arrange(cfg, bundle.Surface, tools.Arrangement{Reset: true})
				}})
		}
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Every toolset and every place reads as it should"})
	}
	return out, nil
}

// A catalog of tools whose definitions take the share of the context window that turns tool search on while it is turned off, or the tools
// of the search turned off while its settings would have it on
func (c checks) search(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	assembly := c.tools.Catalog(cfg)
	s := assembly.Searching
	switch {
	case assembly.Found == 0:
		return nil, nil
	case s.Enabled == toolsconfig.SearchOff && assembly.Tokens >= assembly.Threshold:
		return []doctor.Finding{{Status: doctor.Note, Text: "Tool search is off while " + strs.Count(assembly.Found, "tool") +
			" it would find are sent with every message", Detail: "about " + strs.Count(assembly.Tokens, "token"), Key: "off",
			Fix: "Set When to Automatic under Tool search in /settings, so the agent finds rarely used tools by search and every message is smaller.",
			Repair: func(context.Context) (string, error) {
				return "Set When under Tool search to Automatic.", cfg.Set(toolsconfig.SearchEnabled, toolsconfig.SearchAuto)
			}}}, nil
	case assembly.Muted:
		return []doctor.Finding{{Status: doctor.Warn, Text: "The tool search tools are turned off, so tool search is off regardless of its settings",
			Key: "tools", Fix: "Turn the Tool search tools on in /tools, or set When to Never under Tool search in /settings.",
			Repair: func(context.Context) (string, error) {
				turned, err := c.tools.Turn(cfg, []string{"Tool search"}, true)
				return turned.Said, err
			}}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Tool search matches its settings"}}, nil
}

// ready reports the profile's enabled tools that can't run according to their checks, grouped by the missing requirement, in the
// agent's tool order. It also reports turned-off tool names that do not match any tool.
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
			// A check that needs a session to answer counts as one that can run, as the agent's own listing asks it in one
			defer func() {
				if recover() != nil {
					can[i] = true
				}
			}()
			can[i] = def.Check(env)
		})
	}
	group.Wait()
	// Titles of the tools that can't run, by what they lack
	lacking := map[string][]string{}
	var order []string
	for i, def := range defs {
		if can[i] {
			continue
		}
		why := "It lacks something it needs."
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
		out = append(out, doctor.Finding{Status: doctor.Note, Text: strs.And(titles) + " can't run", Detail: strings.TrimSuffix(why, "."),
			Key: "lacks:" + strings.Join(titles, ","), Fix: why + " Or turn " + them + " off in /tools."})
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
			out = append(out, doctor.Finding{Status: doctor.Note, Text: "The tools turned off name " + name + ", which no tool is",
				Key: "unknown:" + name, Repair: func(context.Context) (string, error) {
					kept := slices.DeleteFunc(slices.Clone(cfg.GetStringSlice(toolsconfig.Disabled)), func(n string) bool { return n == name })
					return "Took " + name + " out of the tools turned off", cfg.Set(toolsconfig.Disabled, kept)
				}})
		}
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Every tool turned on can run"})
	}
	return out, nil
}

// Tools that run code and are turned on, held back from every session while the tools that run commands are off or can't run. false while
// none is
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
	fix := "Turn " + them + " off in /tools so " + them + " stay off whatever the " + why.Group + " does."
	switch {
	case why.Group == "":
	case why.Lacks != "":
		fix = "Set the " + why.Group + " up so it can run: " + strs.Full(why.Lacks) + " Or " + strs.Lower(fix)
	default:
		fix = "Turn the " + why.Group + " on in /tools to use " + them + ", or " + strs.Lower(fix)
	}
	finding := doctor.Finding{Status: doctor.Note, Text: strs.And(titles) + verb + " held back, as " + why.Said(), Fix: fix,
		Detail: "tools that run code the agent writes are offered only beside a tool that runs commands", Key: "held:" + strings.Join(names, ",")}
	finding.Repair = func(context.Context) (string, error) {
		turned, err := c.tools.Turn(cfg, names, false)
		return turned.Said, err
	}
	return finding, true
}
