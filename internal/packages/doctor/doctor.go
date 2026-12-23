package doctor

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	packagesserver "github.com/lotekrelay/icebath/v2/internal/packages/server"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
	"github.com/lotekrelay/icebath/v2/pkg/termux"
)

type checks struct {
	packages *packages.Packages
}

// Register adds package health checks to the doctor.
func Register(host *doctor.Doctor, pk *packages.Packages) {
	host.Register(checks{packages: pk})
}

// Checks returns the checks of the programs, their PATH links, the core commands, and on Android the programs from Termux.
func (c checks) Checks(*config.Config) []doctor.Check {
	out := []doctor.Check{
		{Name: "packages.programs", Title: "Programs", Area: doctor.AreaPrograms, Order: 10, Limit: time.Minute, Run: c.programs},
		{Name: "packages.path", Title: "Programs on PATH", Area: doctor.AreaPrograms, Order: 20, Run: c.path},
		{Name: "packages.commands", Title: "Core commands", Area: doctor.AreaPrograms, Order: 25, Limit: time.Minute, Run: c.commands},
	}
	if packages.OnAndroid(packages.CurrentTarget()) {
		out = append(out, doctor.Check{Name: "packages.termux", Title: "Programs from Termux", Area: doctor.AreaPrograms, Order: 30,
			Limit: time.Minute, Run: c.termux})
	}
	return out
}

// termux checks Termux-installed packages on Android for broken binaries, missing dependencies, and missing library paths.
func (c checks) termux(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	good := 0
	for _, closure := range c.packages.Closures() {
		name := closure.Name
		repair := func(ctx context.Context) (string, error) {
			lines := &lines{}
			ok, err := c.packages.Check(ctx, cfg, []string{name}, lines)
			switch {
			case err != nil:
				return "", err
			case !ok:
				return "", lines.failure(name + " still does not have its libraries.")
			}
			return "Reinstalled " + name + " from Termux repository", nil
		}
		fine := true
		if closure.Broken != "" {
			fine = false
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: name + " from Termux repository failed to run", Detail: closure.Broken,
				Fix: "Reinstall it with /programs check " + name + ", or /doctor fix.", Repair: packagesserver.Held(repair, "Reinstalling "+name),
				Key: "termux:" + name})
		}
		if len(closure.Wanted) > 0 {
			fine = false
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: name + " requires missing Termux packages",
				Detail: strs.And(closure.Wanted), Fix: "Install them in Termux with " + termux.Install(closure.Wanted...) + ".",
				Key: "termux-wanted:" + name})
		}
		if len(closure.Stranded) > 0 {
			fine = false
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Some " + name + " binaries cannot find their shared libraries",
				Detail: strings.Join(closure.Stranded, ", "), Fix: "Built without a library path. Install Termux " +
					strings.Fields(closure.Taken[0])[0] + " with " + termux.Install(strings.Fields(closure.Taken[0])[0]) + ".",
				Key: "termux-stranded:" + name})
		}
		if fine {
			good++
		}
	}
	if good > 0 && len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "All Termux programs have their required libraries"})
	}
	return out, nil
}

// path verifies image-bundled programs and PATH command symlinks.
func (c checks) path(context.Context, *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	lost := map[string]bool{}
	for name := range c.packages.Shipped() {
		if why := c.packages.Lost(name); why != "" {
			lost[strs.Full(why)] = true
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Image-bundled " + name + " is missing", Detail: why,
				Fix: "Pull the latest icebath image and recreate the container without masking its program directory.", Key: "lost:" + name})
		}
	}
	if !c.packages.Linking() {
		return out, nil
	}
	repair := func(ctx context.Context) (string, error) {
		if problems := c.packages.Upkeep(ctx); len(problems) > 0 {
			return "", errors.New(strings.Join(problems, " "))
		}
		return "Linked program commands into " + packages.LinkFolder(), nil
	}
	problems := slices.DeleteFunc(c.packages.Unlinked(), func(problem string) bool { return lost[problem] })
	for _, problem := range problems {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Program command is not linked on PATH", Detail: problem,
			Fix:    "Remove the conflicting file if not managed by icebath, then run /doctor fix.",
			Repair: packagesserver.Held(repair, "Linking program commands"), Key: "unlinked:" + problem})
	}
	if len(problems) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Program commands are linked into " + packages.LinkFolder()})
	}
	return out, nil
}

// programs checks that profile-used and required programs are installed, working, and at their pinned versions.
func (c checks) programs(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	programs, err := c.packages.List(cfg)
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	good := 0
	for _, program := range programs {
		if !program.Used && len(program.NeededBy) == 0 {
			continue
		}
		name, title := program.Name, program.Title
		repair := func(ctx context.Context) (string, error) {
			lines := &lines{}
			ok, err := c.packages.Check(ctx, cfg, []string{name}, lines)
			switch {
			case err != nil:
				return "", err
			case !ok:
				return "", lines.failure(title + " still does not work.")
			}
			return "Reinstalled " + title, nil
		}
		held := packagesserver.Held(repair, "Reinstalling "+title)
		switch program.Standing {
		case packages.Broken:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: title + " is installed but broken", Key: "broken:" + name,
				Fix: "Reinstall it with /programs check " + name + ", or /doctor fix.", Repair: held})
		case packages.Outdated:
			if program.Pinned != "" && program.Pinned == program.Version {
				good++
				continue
			}
			detail := program.Version
			if program.Build != "" {
				detail += ", build pins " + program.Build
			}
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: title + " does not match the pinned version", Detail: detail,
				Key: "outdated:" + name, Fix: "Install the pinned version with /programs check " + name + ", or /doctor fix.", Repair: held})
		case packages.Unsupported:
			if program.Unsupported != "" {
				out = append(out, doctor.Finding{Status: doctor.Warn, Text: title + " is not supported on this platform",
					Detail: program.Unsupported, Key: "unsupported:" + name})
			}
		case packages.Current:
			good++
		}
	}
	if good > 0 && len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Profile programs are installed and working"})
	}
	return out, nil
}

// Commands the agent's tools reach for, with the purpose shown when one is missing.
var coreCommands = []struct{ command, purpose string }{
	{"git", "version control and code tools"},
	{"rg", "fast file search (search falls back to slower scanning)"},
	{"node", "Node-based tools and language servers"},
}

// commands resolves the core commands the agent's tools run, the way icebath runs them (profile PATH, then the managed store, then
// the folders tools install to outside PATH), and offers to install a missing one.
func (c checks) commands(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	target := packages.CurrentTarget()
	for _, core := range coreCommands {
		found, err := c.packages.Resolve(cfg, core.command, "")
		if err != nil {
			return nil, err
		}
		program := found.Program
		path := found.Path()
		switch {
		case path != "" && core.command == "git" && runtime.GOOS == "darwin" && path == "/usr/bin/git" && !commandLineTools(ctx):
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "git is the macOS placeholder that needs the Command Line Tools",
				Detail: path, Fix: "Run xcode-select --install, or install git with /programs install " + packages.Git + ".",
				Key: "commands:git-stub", Repair: c.provide(cfg, program)})
		case path != "":
			where := "on PATH"
			if found.Found == packages.FoundStore {
				where = "from the managed store"
			} else if found.Found == packages.FoundKnownDir {
				where = "outside PATH"
			}
			out = append(out, doctor.Finding{Status: doctor.Good, Text: core.command + " is available " + where, Detail: path})
		case packages.OnAndroid(target) && core.command == "node":
			out = append(out, doctor.Finding{Status: doctor.Note, Text: "Node.js is not installed", Detail: "Needed for " + core.purpose + ".",
				Fix: "Install it in Termux with " + termux.Install("nodejs") + ".", Key: "commands:node"})
		default:
			finding := doctor.Finding{Status: doctor.Warn, Text: core.command + " was not found", Detail: "Needed for " + core.purpose + ".",
				Key: "commands:" + core.command}
			if program != "" {
				finding.Fix, finding.Repair = "Install it with /programs install "+program+", or /doctor fix.", c.provide(cfg, program)
			}
			out = append(out, finding)
		}
	}
	return out, nil
}

// provide returns a repair that installs program, or nil when no managed program provides the command.
func (c checks) provide(cfg *config.Config, program string) func(ctx context.Context) (string, error) {
	if program == "" {
		return nil
	}
	return packagesserver.Held(func(ctx context.Context) (string, error) {
		path, err := c.packages.Provide(ctx, cfg, program)
		if err != nil {
			return "", err
		}
		return "Installed " + program + " at " + path, nil
	}, "Installing "+program)
}

// commandLineTools reports whether the macOS Command Line Tools are installed, which the /usr/bin/git placeholder needs.
func commandLineTools(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return proc.Helper(ctx, nil, "xcode-select", "-p").Run() == nil
}

// lines captures error lines from a repair run.
type lines struct {
	bad []string
}

func (l *lines) Line(text string, tone packages.Tone) {
	if tone == packages.ToneBad {
		l.bad = append(l.bad, strings.TrimSpace(text))
	}
}

func (l *lines) Status(string) {}

func (l *lines) Live() bool { return false }

// failure returns an error from captured failure lines, or fallback if none were emitted.
func (l *lines) failure(fallback string) error {
	if len(l.bad) == 0 {
		return errors.New(fallback)
	}
	return errors.New(strings.Join(l.bad, " "))
}
