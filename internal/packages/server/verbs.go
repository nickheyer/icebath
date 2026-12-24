package server

import (
	"context"
	"errors"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Verbs is the one verb layer of the programs: PackageService and /programs list the programs, work out what can be done to each, and
// run every operation through it, so both say the same things and keep the same rules.
type Verbs struct {
	config   *config.Config
	packages *packages.Packages
}

// NewVerbs returns the verb layer over the programs p manages for the profiles cfg serves.
func NewVerbs(cfg *config.Config, p *packages.Packages) *Verbs {
	return &Verbs{config: cfg, packages: p}
}

// Packages returns the programs the verbs act on.
func (v *Verbs) Packages() *packages.Packages {
	return v.packages
}

// List returns every program, Python package set and kept file of cfg's profile, ordered by feature and title.
func (v *Verbs) List(cfg *config.Config) ([]packages.Program, error) {
	programs, err := v.packages.List(cfg)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(programs, func(a, b packages.Program) int {
		if c := strings.Compare(a.Feature, b.Feature); c != 0 {
			return c
		}
		return strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title))
	})
	return programs, nil
}

// Program returns the program, Python set or kept file of cfg's profile called name, or an UnknownError.
func (v *Verbs) Program(cfg *config.Config, name string) (packages.Program, error) {
	programs, err := v.List(cfg)
	if err != nil {
		return packages.Program{}, err
	}
	for _, program := range programs {
		if strings.EqualFold(program.Name, name) {
			return program, nil
		}
	}
	return packages.Program{}, &packages.UnknownError{Name: name}
}

// Section returns the settings section that configures program in cfg, or empty when the program names none or cfg does not know it.
func Section(cfg *config.Config, program packages.Program) string {
	if program.Section == "" {
		return ""
	}
	if _, known := cfg.Section(program.Section); !known {
		return ""
	}
	return program.Section
}

// Action is one thing a person can do to a program now: the /programs verb that does it, what it does, and the question to ask before
// it when it deletes files or changes the program for every profile on this computer.
type Action struct {
	Verb, About, Confirm string
}

// installed reports whether the program is on disk, broken or not.
func installed(p packages.Program) bool {
	switch p.Standing {
	case packages.Current, packages.Outdated, packages.Broken:
		return true
	}
	return false
}

// Actions works out what a person can do to p now, in the order a client offers them.
func Actions(p packages.Program) []Action {
	if p.Standing == packages.Unsupported {
		return nil
	}
	title := p.Title
	if p.Kept {
		return []Action{{Verb: "check", About: "Check that the stored files are intact"},
			{Verb: "remove", About: "Delete the stored files, which the feature downloads again when it needs them",
				Confirm: "Delete " + title + "? Its feature downloads it again when it needs it."}}
	}
	var out []Action
	switch p.Standing {
	case packages.Current:
		if p.Removed {
			out = append(out, Action{Verb: "install", About: "Use it in this profile again"})
		} else {
			out = append(out, Action{Verb: "check", About: "Check the installation and reinstall it when it is broken"})
		}
	case packages.Outdated:
		about := "Install the pinned version, " + p.Pinned
		if p.Python {
			about = "Reinstall it with the pinned package versions"
		}
		out = append(out, Action{Verb: "install", About: about})
	case packages.Broken:
		out = append(out, Action{Verb: "check", About: "Diagnose and reinstall the broken program"})
	default:
		if p.Python || p.Pinned != "" {
			about := "Download and install it"
			if p.Removed {
				about = "Download and install it, and use it in this profile again"
			}
			out = append(out, Action{Verb: "install", About: about})
		}
	}
	if p.Python {
		out = append(out, Action{Verb: "update", About: "Update its Python packages to the newest compatible versions",
			Confirm: "Update the Python packages of " + title + " for every profile on this computer?"})
		if p.Updated {
			out = append(out, Action{Verb: "reset", About: "Go back to the Python packages this icebath build pins",
				Confirm: "Reset " + title + " to the Python packages this build pins, for every profile on this computer?"})
		}
	} else {
		out = append(out, Action{Verb: "update", About: "Update it to the newest version and install it",
			Confirm: "Update " + title + " for every profile on this computer?"},
			Action{Verb: "pin", About: "Pin it to a version every profile on this computer uses"})
		if p.Build != "" && p.Pinned != p.Build {
			out = append(out, Action{Verb: "reset", About: "Go back to the version this build pins, " + p.Build,
				Confirm: "Reset " + title + " to " + p.Build + " for every profile on this computer?"})
		}
	}
	if removable(p) {
		out = append(out, removal(p))
	}
	if installed(p) && !p.Python {
		out = append(out, Action{Verb: "env", About: "Show the environment variables it needs to run"})
	}
	return out
}

// removable reports whether the profile can remove p: a required program, or one another program needs, stays.
func removable(p packages.Program) bool {
	switch {
	case !p.Python && (!p.Optional || len(p.NeededBy) > 0):
		return false
	case p.Used:
		return true
	}
	return installed(p) && !p.Shared
}

// removal returns the remove action of p, saying what removing does in this case.
func removal(p packages.Program) Action {
	title := p.Title
	shared := p.Shared && installed(p)
	about, question := "Uninstall it from this computer", "Delete "+title+" from this computer?"
	switch {
	case shared && p.Default:
		about, question = "Skip it in this profile and keep it for other profiles", "Skip "+title+" in this profile? Other profiles still use it."
	case shared:
		about, question = "Stop using it in this profile and keep it for other profiles",
			"Stop using "+title+" in this profile? Other profiles still use it."
	case p.Python:
		about, question = "Delete its Python packages", "Delete the Python packages of "+title+"?"
	case p.Default && installed(p):
		about = "Uninstall it and skip it in later installs of this profile"
	case p.Default:
		about, question = "Skip it in later installs of this profile", "Skip "+title+" in later installs of this profile?"
	}
	return Action{Verb: "remove", About: about, Confirm: question}
}

// Note says in one sentence where p stands and what to do about it, naming the /programs verb, or nothing when nothing needs doing.
func Note(p packages.Program) string {
	name := p.Name
	switch p.Standing {
	case packages.Unsupported:
		return strs.Full(p.Unsupported)
	case packages.Broken:
		return "The installation is broken. /programs check " + name + " repairs it."
	case packages.Outdated:
		if p.Python {
			return "It was built with older package versions. /programs install " + name + " reinstalls it."
		}
		return "It is not the pinned version. /programs install " + name + " installs the pinned one."
	case packages.Current:
		switch {
		case p.Kept:
			return ""
		case p.Removed && p.Shared:
			return "Removed from this profile and still used by other profiles."
		case p.Shared && !p.Used:
			return "Installed for other profiles. /programs install " + name + " uses it in this profile too."
		}
		return ""
	}
	switch {
	case p.Provided:
		return "The system package that installed icebath supplies it."
	case !p.Python && p.Pinned == "":
		return "No version is pinned. /programs pin " + name + " <version> pins one."
	case p.Removed:
		return "Removed from this profile. /programs install " + name + " uses it again."
	case !p.Optional && !p.Python:
		return "Required and missing. /programs install " + name + " installs it."
	}
	return ""
}

// Changes lists in words what an update plan would do: each program moving to its newest version, the Python sets resolved again or
// reinstalled, and the feature packages updated.
func Changes(plan *packages.Plan) []string {
	var moves, clauses []string
	for _, newer := range plan.Packages {
		if newer.Failure == "" {
			moves = append(moves, Move(newer))
		}
	}
	if len(moves) > 0 {
		clauses = append(clauses, strs.And(moves))
	}
	if len(plan.Sets) > 0 {
		clauses = append(clauses, "bring "+strs.And(plan.Sets)+" up to date")
	}
	if n := len(plan.Environments); n > 0 {
		clauses = append(clauses, "update "+strs.Count(n, "Python package"))
	}
	if n := len(plan.Node); n > 0 {
		clauses = append(clauses, "update "+strs.Count(n, "Node package"))
	}
	return clauses
}

// Move says in words the update of one program.
func Move(newer packages.Newer) string {
	switch {
	case newer.Rebuilt:
		return "refresh the downloads of " + newer.Name + " " + newer.Newest
	case newer.Pinned == "":
		return "pin " + newer.Name + " at " + newer.Newest
	}
	return "update " + newer.Name + " from " + newer.Pinned + " to " + newer.Newest
}

// errWide refuses a connection held to one profile what changes the programs of every profile on this computer.
var errWide = errors.New("This changes the programs of every profile on this computer, so a connection held to one profile cannot do it. " +
	"Connect for the whole settings folder.")

// Wide refuses the request in ctx when its connection is held to one profile (server.Scoped): pinning, updating and cleaning change the
// programs of every profile on this computer.
func Wide(ctx context.Context) error {
	if _, scoped := server.Scoped(ctx); scoped {
		return connect.NewError(connect.CodePermissionDenied, errWide.Error())
	}
	return nil
}

// HeldWide wraps a repair that changes every profile's programs on this computer, such as a security repair that updates them, so Wide
// refuses it to a connection held to one profile. The refusal comes back as a plain sentence without its code, because the security
// audit and the doctor say a failed repair in words.
func HeldWide(repair func(ctx context.Context) (string, error)) func(ctx context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		if refused, ok := errors.AsType[*connect.Error](Wide(ctx)); ok {
			return "", errors.New(refused.Message())
		}
		return repair(ctx)
	}
}

// Holds refuses what, an operation that downloads, runs, changes or deletes programs on the server's computer, to anyone but the user
// of an icebath client: a chat sender (tools.AuthorOf) and a sender who may not lower a protection (tools.GuardOf) are refused, and a
// connection is held to CanLower as PackageService holds it (server.Demand), which refuses an agent's own ticket and a ticket without
// the capability. /programs and the programs' doctor repairs hold their operations with it, and PackageService with its guard.
func Holds(ctx context.Context, what string) error {
	switch {
	case tools.AuthorOf(ctx) != (tools.Author{}):
		return connect.NewError(connect.CodePermissionDenied, what+" installs or changes programs on the server's computer, so it runs only "+
			"from an icebath client, not from a chat app.")
	case tools.GuardOf(ctx) != "":
		return connect.NewError(connect.CodePermissionDenied, what+" installs or changes programs on the server's computer, so it was not "+
			"run. "+tools.GuardOf(ctx))
	}
	return server.Demand(ctx, server.CanLower, what)
}

// Held wraps a doctor repair that installs, repairs or links programs, so it runs only as Holds allows. The doctor says the refusal as
// a sentence of its own.
func Held(repair func(ctx context.Context) (string, error), what string) func(ctx context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		err := Holds(ctx, what)
		if refused, ok := errors.AsType[*connect.Error](err); ok {
			return "", errors.New(refused.Message())
		}
		if err != nil {
			return "", err
		}
		return repair(ctx)
	}
}
