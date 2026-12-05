package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	packagesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/packages/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Page of one program or Python set: what it is, how it stands, what can be done to it and what its feature adds
func (p *page) programPage(name string) tea.Cmd {
	t := p.kit.Env.Theme
	title := name
	if program := p.program(name); program != nil {
		title = program.GetTitle()
	}
	var jobs []*job
	view := cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   title,
		Key:     Screen + ":" + name,
		Context: cards.HubContext,
		Primary: "hub.use",
		// The intro describes the program, and its state shows under each row with its versions, so no row moves when an install or an
		// update changes it
		Intro: func() []string { return []string{p.program(name).GetAbout() + "."} },
		Detail: func(i int) []string {
			if i < 0 || i >= len(jobs) {
				return nil
			}
			var lines []string
			if program := p.program(name); program != nil {
				lines = detail(program, t)[1:]
			}
			return append(lines, jobs[i].about+".")
		},
		Facts: func(int) []render.Fact {
			if program := p.program(name); program != nil {
				return programFacts(program)
			}
			return nil
		},
		Empty:   func() string { return "No actions yet." },
		Columns: []render.Column{{}, {Flex: 1}},
		Rows: func() [][]string {
			jobs = p.programJobs(name)
			cells := make([][]string, len(jobs))
			for i, j := range jobs {
				cells[i] = []string{j.title, render.Dim(j.about, t)}
			}
			return cells
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(jobs) {
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: jobs[i].verb}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd { return jobs[i].run(l) },
		},
	})
	p.views.Add(view)
	return p.hub.Push(view)
}

// What can be done to one program, by how it stands and what the profile chose of it, then what its feature adds
func (p *page) programJobs(name string) []*job {
	program := p.program(name)
	if program == nil || program.GetState() == packagesv1.State_STATE_UNSUPPORTED {
		return nil
	}
	title, python := program.GetTitle(), program.GetPython()
	install := func(*cards.List) tea.Cmd { return p.install("Installing "+title, name) }
	check := func(*cards.List) tea.Cmd {
		return p.job("Checking "+title, func(t *packagesv1.Terminal) (Stream, error) {
			return p.service.Check(p.kit.Env.Ctx, &packagesv1.CheckRequest{Profile: p.profile, Terminal: t, Names: []string{name}})
		})
	}
	var jobs []*job
	switch program.GetState() {
	case packagesv1.State_STATE_CURRENT:
		if program.GetRemoved() {
			jobs = append(jobs, &job{title: "Install", about: "Install it with the others again in this profile", verb: "install", run: install})
		} else {
			jobs = append(jobs, &job{title: "Check", about: "Make sure it works, installing it again when it does not", verb: "check", run: check})
		}
	case packagesv1.State_STATE_OUTDATED:
		about := "Install the pinned version, " + program.GetPinned()
		if python {
			about = "Install it again with the versions icebath pins now"
		}
		jobs = append(jobs, &job{title: "Install", about: about, verb: "install", run: install})
	case packagesv1.State_STATE_BROKEN:
		jobs = append(jobs, &job{title: "Check", about: "Find what is wrong with it and install it again", verb: "check", run: check})
	default:
		if !python && program.GetPinned() == "" {
			break
		}
		about := "Download and install it"
		if program.GetRemoved() {
			about = "Install it, and install it with the others again in this profile"
		}
		jobs = append(jobs, &job{title: "Install", about: about, verb: "install", run: install})
	}
	if python {
		jobs = append(jobs, &job{title: "Update", about: "Update its Python packages to the newest compatible versions", verb: "update",
			run: func(l *cards.List) tea.Cmd { return p.updateSet(l, name, title) }})
		if program.GetUpdated() {
			jobs = append(jobs, &job{title: "Reset", about: "Go back to the Python packages this build of icebath pins", verb: "reset",
				run: func(l *cards.List) tea.Cmd {
					l.Confirm(cards.Question{Text: "Reset " + title + " to this build's pinned Python packages, for every profile on this computer?",
						Verb: "Reset"}, func() tea.Cmd {
						return p.job("Resetting "+title, func(t *packagesv1.Terminal) (Stream, error) {
							return p.service.Pin(p.kit.Env.Ctx, &packagesv1.PinRequest{Profile: p.profile, Terminal: t, Name: name})
						})
					})
					return nil
				}})
		}
	} else {
		jobs = append(jobs,
			&job{title: "Update", about: "Move it to its newest version and install it", verb: "update",
				run: func(l *cards.List) tea.Cmd { return p.updateOne(l, name) }},
			&job{title: "Pin", about: "Use the version you name from now on", verb: "pin",
				run: func(*cards.List) tea.Cmd { return p.pin(name) }})
		if build := program.GetBuild(); build != "" && program.GetPinned() != build {
			jobs = append(jobs, &job{title: "Reset", about: "Go back to version " + build + ", the one this build of icebath pins", verb: "reset",
				run: func(l *cards.List) tea.Cmd {
					l.Confirm(cards.Question{Text: "Reset " + name + "?", Verb: "Reset"},
						func() tea.Cmd {
							return p.job("Resetting "+name, func(t *packagesv1.Terminal) (Stream, error) {
								return p.service.Pin(p.kit.Env.Ctx, &packagesv1.PinRequest{Profile: p.profile, Terminal: t, Name: name})
							})
						})
					return nil
				}})
		}
	}
	if removable(program) {
		jobs = append(jobs, p.removeJob(program))
	}
	if installed(program) && !python {
		jobs = append(jobs, &job{title: "Variables", about: "What other programs need to run it", verb: "show",
			run: func(*cards.List) tea.Cmd { return p.variables(name, []string{name}) }})
	}
	for _, action := range p.added[name] {
		jobs = append(jobs, &job{title: action.Title, about: action.About, verb: action.Verb,
			run: func(*cards.List) tea.Cmd {
				return action.Run(&Page{Kit: p.kit, Profile: p.profile})
			}})
	}
	return jobs
}

// removable reports whether the profile can remove a program. A required program, or an optional program that another installed program
// needs, can't be removed. Any other program or Python set can be removed when the profile uses it, or when it is installed and not shared
// with other profiles.
func removable(program *packagesv1.Program) bool {
	switch {
	case !program.GetPython() && (!program.GetOptional() || len(program.GetNeededBy()) > 0):
		return false
	case program.GetUsed():
		return true
	}
	return installed(program) && !program.GetShared()
}

// Row that removes a program from the profile, saying whether it leaves this computer or stays for the other profiles that use it
func (p *page) removeJob(program *packagesv1.Program) *job {
	name, title := program.GetName(), program.GetTitle()
	kept := program.GetShared() && installed(program)
	about, question := "Delete it from this computer", "Delete "+title+" from this computer?"
	switch {
	case kept && program.GetDefault():
		about, question = "Skip it in this profile's installs. Other profiles keep it", "Skip "+title+" in this profile's installs? "+
			"Other profiles keep it on this computer."
	case kept:
		about, question = "Stop using it in this profile. Other profiles keep it", "Stop using "+title+" in this profile? Other profiles keep it "+
			"on this computer."
	case program.GetPython():
		about, question = "Delete its Python packages", "Delete the Python packages for "+title+"?"
	case program.GetDefault() && installed(program):
		about = "Delete it from this computer, and skip it in this profile's installs"
	case program.GetDefault():
		about, question = "Skip it in this profile's installs", "Skip "+title+" in this profile's installs?"
	}
	return &job{title: "Remove", about: about, verb: "remove",
		run: func(l *cards.List) tea.Cmd {
			l.Confirm(cards.Question{Text: question, Verb: "Remove", Deletes: !kept && installed(program)}, func() tea.Cmd {
				return p.job("Removing "+title, func(t *packagesv1.Terminal) (Stream, error) {
					return p.service.Remove(p.kit.Env.Ctx, &packagesv1.RemoveRequest{Profile: p.profile, Terminal: t, Names: []string{name}})
				})
			})
			return nil
		}}
}

// Looks up the newest version of one program with a spinner, then asks before moving it there, or says it is up to date
func (p *page) updateOne(l *cards.List, name string) tea.Cmd {
	p.hub.Busy("Looking up the newest version of " + name + "...")
	return tui.Async(func() func() tea.Cmd {
		reply, err := p.service.Updates(p.kit.Env.Ctx, &packagesv1.UpdatesRequest{Profile: p.profile, Names: []string{name}})
		return func() tea.Cmd {
			p.hub.Quiet()
			if err != nil {
				return p.hub.Fail(tui.Reason(err))
			}
			for _, newer := range reply.GetPrograms() {
				if newer.GetFailure() != "" {
					return p.hub.Fail("The newest version of " + name + " could not be found. " + strs.Full(newer.GetFailure()))
				}
				l.Confirm(cards.Question{Text: strs.Capital(move(newer)) + "?", Verb: "Update"}, func() tea.Cmd {
					return p.job("Updating "+name, func(t *packagesv1.Terminal) (Stream, error) {
						return p.service.Update(p.kit.Env.Ctx, &packagesv1.UpdateRequest{Profile: p.profile, Terminal: t, Names: []string{name}})
					})
				})
				return nil
			}
			return p.hub.Done(name + " is up to date.")
		}
	})
}

// Asks before working the Python packages of a set out again, which only the update itself can find, then updates it on a job page
func (p *page) updateSet(l *cards.List, name, title string) tea.Cmd {
	l.Confirm(cards.Question{Text: "Look for newer Python packages for " + title + " and install them, for every profile on this computer?",
		Verb: "Update"}, func() tea.Cmd {
		return p.job("Updating "+title, func(t *packagesv1.Terminal) (Stream, error) {
			return p.service.Update(p.kit.Env.Ctx, &packagesv1.UpdateRequest{Profile: p.profile, Terminal: t, Names: []string{name}})
		})
	})
	return nil
}

// What an update does to a program, as a clause: the version it moves to, or the newer downloads of the version it stays on
func move(newer *packagesv1.Newer) string {
	switch name := newer.GetName(); {
	case newer.GetRebuilt():
		return "take the newer downloads for " + name + " " + newer.GetNewest()
	case newer.GetPinned() == "":
		return "pin " + name + " at " + newer.GetNewest()
	default:
		return "move " + name + " from " + newer.GetPinned() + " to " + newer.GetNewest()
	}
}

// Asks for a version and pins the program to it, installing it when it is installed
func (p *page) pin(name string) tea.Cmd {
	current := ""
	if program := p.program(name); program != nil {
		current = program.GetPinned()
	}
	field := cards.Field{Label: "Version", Value: current, Select: true,
		Help: "Every profile on this computer uses this " + name + " version.",
		Check: func(value string) string {
			switch value = strings.TrimSpace(value); {
			case value == "":
				return "Enter a version to pin."
			case strings.ContainsAny(value, " \t"):
				return "A version has no spaces."
			}
			return ""
		}}
	return p.kit.Ask(p.hub, "Pin", field, "Pin", func(version string) tea.Cmd {
		return p.job("Pinning "+name, func(t *packagesv1.Terminal) (Stream, error) {
			return p.service.Pin(p.kit.Env.Ctx, &packagesv1.PinRequest{Profile: p.profile, Terminal: t, Name: name, Version: version})
		})
	})
}
