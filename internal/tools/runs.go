package tools

import (
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/coderun"
)

// Runs classifies whether a tool executes model-authored commands or code.
type Runs int

const (
	// Tool executes fixed parameters without running model-authored code or commands.
	RunsNothing Runs = iota
	// Tool executes model-authored shell commands (e.g., terminal).
	RunsCommands
	// Tool executes model-authored code or scripts (e.g., Python, browser scripts, build steps); gated on having a RunsCommands tool enabled.
	RunsCode
)

// ruled converts def and its availability state into a coderun.Tool descriptor.
func ruled(def Def, on bool, lacks string, left bool) coderun.Tool {
	return coderun.Tool{Name: def.Name, Group: def.Group, Commands: def.Runs == RunsCommands, Code: def.Runs == RunsCode, On: on, Lacks: lacks,
		Left: left}
}

// gated filters out RunsCode tools from defs if no RunsCommands tool is present.
func gated(defs []Def) []Def {
	list := make([]coderun.Tool, len(defs))
	for i, def := range defs {
		list[i] = ruled(def, true, "", false)
	}
	places, _ := coderun.Held(list)
	if len(places) == 0 {
		return defs
	}
	out := make([]Def, 0, len(defs)-len(places))
	for i, def := range defs {
		if !slices.Contains(places, i) {
			out = append(out, def)
		}
	}
	return out
}

// unrun reports why the session in env has no command-execution tool available, if none can run.
func (r *Registry) unrun(env *Env) (coderun.Why, bool) {
	off, profile, place := disabledSet(env.Config), env.Config.Profile(), r.root().Select(env.Config, env.Platform)
	var list []coderun.Tool
	for _, def := range r.root().Tools() {
		if def.Runs != RunsCommands || def.Profile != "" && def.Profile != profile {
			continue
		}
		on, lacks := !off[def.Name] && place.Holds(def.Name), ""
		if on {
			lacks = Lacking(def, env)
		}
		list = append(list, ruled(def, on, lacks, false))
	}
	return coderun.Shut(list)
}

// withhold removes RunsCode tools from offered when no RunsCommands tool is available, recording per-tool refusal reasons on env.
func (r *Registry) withhold(env *Env, offered []Def) []Def {
	env.withheld = nil
	list := make([]coderun.Tool, 0, len(offered))
	code, in := false, map[string]bool{}
	for _, def := range offered {
		list = append(list, ruled(def, true, "", false))
		code = code || def.Runs == RunsCode
		in[def.Name] = true
	}
	if !code {
		return offered
	}
	// Inspect unoffered command tools to distinguish config/setup blocks from assembler filtering (e.g., subagent toolsets).
	off, profile, checks := disabledSet(env.Config), env.Config.Profile(), env.Fresh()
	place := r.root().Select(env.Config, env.Platform)
	for _, def := range r.root().Tools() {
		if def.Runs != RunsCommands || in[def.Name] || def.Profile != "" && def.Profile != profile {
			continue
		}
		on, lacks := !off[def.Name] && place.Holds(def.Name), ""
		if on {
			lacks = Lacking(def, checks)
		}
		list = append(list, ruled(def, on, lacks, on && lacks == ""))
	}
	places, why := coderun.Held(list)
	if len(places) == 0 {
		return offered
	}
	env.withheld = map[string]string{}
	out := make([]Def, 0, len(offered))
	for i, def := range offered {
		if slices.Contains(places, i) {
			env.withheld[def.Name] = why.Model(def.Name)
			continue
		}
		out = append(out, def)
	}
	return out
}

// Withholds reports whether tool name is a RunsCode tool withheld in env because command execution is unavailable.
func (r *Registry) Withholds(env *Env, name string) bool {
	if env.withheld[name] != "" {
		return true
	}
	def, ok := r.Def(name)
	if !ok || def.Runs != RunsCode {
		return false
	}
	_, shut := r.unrun(env.Fresh())
	return shut
}

// heldBack populates user-facing blocking reasons in lacks for enabled RunsCode tools withheld due to missing command tools.
func heldBack(defs []Def, off map[string]bool, lacks []string) {
	list := make([]coderun.Tool, len(defs))
	for i, def := range defs {
		list[i] = ruled(def, !off[def.Name], lacks[i], false)
	}
	places, why := coderun.Held(list)
	for _, i := range places {
		lacks[i] = why.Person()
	}
}

// Lacks returns the profile's tools alongside their readiness errors, including code-execution withholding reasons.
func (t *Tools) Lacks(cfg *config.Config) ([]Def, []string) {
	defs := t.Of(cfg)
	env := (&Env{Config: cfg}).Fresh()
	lacks := make([]string, len(defs))
	each(len(defs), func(i int) { lacks[i] = Lacking(defs[i], env) })
	heldBack(defs, disabledSet(cfg), lacks)
	return defs, lacks
}

// Unrun reports why the profile has no command-execution tool available, if none can run.
func (t *Tools) Unrun(cfg *config.Config) (coderun.Why, bool) {
	return t.unrun((&Env{Config: cfg}).Fresh())
}

// Withheld returns enabled RunsCode tools for the profile that are currently blocked because no RunsCommands tool can run, along with the reason.
func (t *Tools) Withheld(cfg *config.Config) ([]Def, coderun.Why) {
	off := disabledSet(cfg)
	env := (&Env{Config: cfg}).Fresh()
	var list []coderun.Tool
	var kept []Def
	for _, def := range t.Of(cfg) {
		if def.Runs == RunsNothing {
			continue
		}
		on, lacks := !off[def.Name], ""
		if on {
			lacks = Lacking(def, env)
		}
		list, kept = append(list, ruled(def, on, lacks, false)), append(kept, def)
	}
	places, why := coderun.Held(list)
	out := make([]Def, 0, len(places))
	for _, i := range places {
		out = append(out, kept[i])
	}
	return out, why
}
