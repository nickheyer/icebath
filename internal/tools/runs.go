package tools

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/coderun"
)

// What of the model's own writing a tool runs
type Runs int

const (
	// Nothing the model writes runs: the tool does what its arguments ask and no more
	RunsNothing Runs = iota
	// Commands the model writes, as the terminal runs them: the door to running what the model writes, which a person shuts by turning the
	// tool off
	RunsCommands
	// Code the model writes by another name than a command, such as a Python script, a script driving a browser or the build steps of a
	// project: running commands by another name, so a session is offered it only while it is offered a tool that runs commands, and a call
	// of it is refused while it is not
	RunsCode
)

// The tool as the rule of the tools that run code sees it: on, what it lacks, and whether what offers the session its tools leaves it out
func ruled(def Def, on bool, lacks string, left bool) coderun.Tool {
	return coderun.Tool{Name: def.Name, Group: def.Group, Commands: def.Runs == RunsCommands, Code: def.Runs == RunsCode, On: on, Lacks: lacks,
		Left: left}
}

// The tools of the list, each on and able to run, but those that run code while none of them runs commands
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

// Why the session of the env is offered no tool that runs commands, true while it is offered none: each such tool turned off for its
// settings or for the place it is on, or unable to run, its check asked with the env's shared answers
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

// The tools an assembler offers the session, those that run code held back while it offers none that runs commands, as the rule holds them
// back: why each is held back is kept on the env for a call of it the model makes anyway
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
	// A tool that runs commands and is not offered is off for the settings or the place, can't run, or was left out by the assembler, such as
	// a subagent's toolsets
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

// Whether the tool of the name runs code and is held back from the session of the env, which is offered no tool that runs commands by its
// settings or by what offered it its tools, such as a tool another tool's words would point the model to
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

// Fills in, over what each tool of the list lacks by its place, why each that runs code is held back while the tools that run commands are
// off or can't run: one that is on and lacks nothing is held back then, which a person reads as what it lacks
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

// Tools the profile's sessions may get, as Of gives them, and what each lacks to run for the profile by its place: a tool that runs code
// lacks the tools that run commands while those are off or can't run
func (t *Tools) Lacks(cfg *config.Config) ([]Def, []string) {
	defs := t.Of(cfg)
	env := (&Env{Config: cfg}).Fresh()
	lacks := make([]string, len(defs))
	each(len(defs), func(i int) { lacks[i] = Lacking(defs[i], env) })
	heldBack(defs, disabledSet(cfg), lacks)
	return defs, lacks
}

// Why the profile's sessions are offered no tool that runs commands, true while they are offered none
func (t *Tools) Unrun(cfg *config.Config) (coderun.Why, bool) {
	return t.unrun((&Env{Config: cfg}).Fresh())
}

// Tools of the profile that run code and are on, held back from its sessions while they are offered no tool that runs commands, and why;
// none while a tool that runs commands is on and can run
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
