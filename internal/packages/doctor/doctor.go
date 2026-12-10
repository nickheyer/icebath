package doctor

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/termux"
)

type checks struct {
	packages *packages.Packages
}

// Register adds package health checks to the doctor.
func Register(host *doctor.Doctor, pk *packages.Packages) {
	host.Register(checks{packages: pk})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	out := []doctor.Check{
		{Name: "packages.programs", Title: "Programs", Area: doctor.AreaPrograms, Order: 10, Limit: time.Minute, Run: c.programs},
		{Name: "packages.path", Title: "Programs on PATH", Area: doctor.AreaPrograms, Order: 20, Run: c.path},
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
				Fix: "Reinstall it in /programs or run doctor repair.", Repair: repair, Key: "termux:" + name})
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
			Fix: "Remove the conflicting file if not managed by icebath, then run doctor repair.", Repair: repair,
			Key: "unlinked:" + problem})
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
		switch program.Standing {
		case packages.Broken:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: title + " is installed but broken", Key: "broken:" + name,
				Fix: "Reinstall it in /programs or run doctor repair.", Repair: repair})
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
				Key: "outdated:" + name, Fix: "Update it in /programs or run doctor repair.", Repair: repair})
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

func (l *lines) Terminal() (bool, int) { return false, 0 }

// failure returns an error from captured failure lines, or fallback if none were emitted.
func (l *lines) failure(fallback string) error {
	if len(l.bad) == 0 {
		return errors.New(fallback)
	}
	return errors.New(strings.Join(l.bad, " "))
}
