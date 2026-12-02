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

// Registers the check of the programs and Python sets the features of the profile use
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

// On a phone, each program installed from Termux's repository: whether its closure still holds (every library it needs in its entry, linked
// from the phone's Termux or among Android's), installed again on repair; the packages of Termux its Depends name that the phone lacks, with
// the line that installs them; and the files of it built with no library path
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
			return "Installed " + name + " again from Termux's repository", nil
		}
		fine := true
		if closure.Broken != "" {
			fine = false
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: name + " from Termux's repository would not run", Detail: closure.Broken,
				Fix: "Install it again in /programs, or let the doctor do it.", Repair: repair, Key: "termux:" + name})
		}
		if len(closure.Wanted) > 0 {
			fine = false
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: name + " needs packages of Termux this phone lacks",
				Detail: strs.And(closure.Wanted), Fix: "Install them in Termux with " + termux.Install(closure.Wanted...) + ".",
				Key: "termux-wanted:" + name})
		}
		if len(closure.Stranded) > 0 {
			fine = false
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Some files of " + name + " find none of their libraries",
				Detail: strings.Join(closure.Stranded, ", "), Fix: "Termux built them with no library path. Install Termux's own " +
					strings.Fields(closure.Taken[0])[0] + " with " + termux.Install(strings.Fields(closure.Taken[0])[0]) + " if you need them.",
				Key: "termux-stranded:" + name})
		}
		if fine {
			good++
		}
	}
	if good > 0 && len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Every program from Termux's repository has the libraries it needs"})
	}
	return out, nil
}

// In the image, or wherever the commands of the programs are to be on PATH: a program of the image missing from its store, and a command
// that is not linked as it should be; the links are made again on repair
func (c checks) path(context.Context, *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	lost := map[string]bool{}
	for name := range c.packages.Shipped() {
		if why := c.packages.Lost(name); why != "" {
			lost[strs.Full(why)] = true
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The " + name + " of the image is missing", Detail: why,
				Fix: "Pull the current image of icebath and make the container again, with no volume over its programs.", Key: "lost:" + name})
		}
	}
	if !c.packages.Linking() {
		return out, nil
	}
	repair := func(ctx context.Context) (string, error) {
		if problems := c.packages.Upkeep(ctx); len(problems) > 0 {
			return "", errors.New(strings.Join(problems, " "))
		}
		return "Linked the commands of the programs into " + packages.LinkFolder(), nil
	}
	problems := slices.DeleteFunc(c.packages.Unlinked(), func(problem string) bool { return lost[problem] })
	for _, problem := range problems {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "A command of the programs is not on PATH", Detail: problem,
			Fix: "Remove what is in its place if icebath did not put it there, then let the doctor link it again.", Repair: repair,
			Key: "unlinked:" + problem})
	}
	if len(problems) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "The commands of the programs are linked into " + packages.LinkFolder()})
	}
	return out, nil
}

// Programs and Python sets the profile uses or that something installed needs: installed but no longer running, behind the version this
// build of icebath pins, or with no build for this computer. The first two are installed again on repair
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
			return "Installed " + title + " again", nil
		}
		switch program.Standing {
		case packages.Broken:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: title + " is installed but no longer runs", Key: "broken:" + name,
				Fix: "Install it again in /programs, or let the doctor do it.", Repair: repair})
		case packages.Outdated:
			if program.Pinned != "" && program.Pinned == program.Version {
				good++
				continue
			}
			detail := program.Version
			if program.Build != "" {
				detail += ", this icebath pins " + program.Build
			}
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: title + " is not the version this icebath works with", Detail: detail,
				Key: "outdated:" + name, Fix: "Update it in /programs, or let the doctor do it.", Repair: repair})
		case packages.Unsupported:
			if program.Unsupported != "" {
				out = append(out, doctor.Finding{Status: doctor.Warn, Text: title + " can't be installed on this computer",
					Detail: program.Unsupported, Key: "unsupported:" + name})
			}
		case packages.Current:
			good++
		}
	}
	if good > 0 && len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "The programs the profile uses are installed and run"})
	}
	return out, nil
}

// What a repair of a program said, kept for the reason it failed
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

// Error of a repair that did not make the program work, its own words when it said any
func (l *lines) failure(fallback string) error {
	if len(l.bad) == 0 {
		return errors.New(fallback)
	}
	return errors.New(strings.Join(l.bad, " "))
}
