package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	packagesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/packages/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// programPage opens the detail screen for a single managed program or Python package set.
func (p *page) programPage(name string) tea.Cmd {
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
		Detail: func(int) []string {
			if program := p.program(name); program != nil {
				return detail(program, p.kit.Env.Theme)
			}
			return nil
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
			t := p.kit.Env.Theme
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

// programJobs returns the available actions for a program based on its state and profile settings.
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
			jobs = append(jobs, &job{title: "Install", about: "Re-enable and install this program for the current profile", verb: "install", run: install})
		} else {
			jobs = append(jobs, &job{title: "Check", about: "Verify the installation and reinstall if broken", verb: "check", run: check})
		}
	case packagesv1.State_STATE_OUTDATED:
		about := "Install the pinned version, " + program.GetPinned()
		if python {
			about = "Reinstall with the currently pinned package versions"
		}
		jobs = append(jobs, &job{title: "Install", about: about, verb: "install", run: install})
	case packagesv1.State_STATE_BROKEN:
		jobs = append(jobs, &job{title: "Check", about: "Diagnose and reinstall the broken program", verb: "check", run: check})
	default:
		if !python && program.GetPinned() == "" {
			break
		}
		about := "Download and install this program"
		if program.GetRemoved() {
			about = "Download, install, and re-enable for this profile"
		}
		jobs = append(jobs, &job{title: "Install", about: about, verb: "install", run: install})
	}
	if python {
		jobs = append(jobs, &job{title: "Update", about: "Update Python packages to the latest compatible versions", verb: "update",
			run: func(l *cards.List) tea.Cmd { return p.updateSet(l, name, title) }})
		if program.GetUpdated() {
			jobs = append(jobs, &job{title: "Reset", about: "Revert to the Python packages pinned by this icebath build", verb: "reset",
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
			&job{title: "Update", about: "Update to the latest version and install", verb: "update",
				run: func(l *cards.List) tea.Cmd { return p.updateOne(l, name) }},
			&job{title: "Pin", about: "Pin to a specific version", verb: "pin",
				run: func(*cards.List) tea.Cmd { return p.pin(name) }})
		if build := program.GetBuild(); build != "" && program.GetPinned() != build {
			jobs = append(jobs, &job{title: "Reset", about: "Reset to the build-pinned version (" + build + ")", verb: "reset",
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
		jobs = append(jobs, &job{title: "Variables", about: "Environment variables needed to run this program", verb: "show",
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

// removable reports whether the current profile can remove a program.
func removable(program *packagesv1.Program) bool {
	switch {
	case !program.GetPython() && (!program.GetOptional() || len(program.GetNeededBy()) > 0):
		return false
	case program.GetUsed():
		return true
	}
	return installed(program) && !program.GetShared()
}

// removeJob builds the Remove action row for a program.
func (p *page) removeJob(program *packagesv1.Program) *job {
	name, title := program.GetName(), program.GetTitle()
	shared := program.GetShared() && installed(program)
	about, question := "Uninstall from this computer", "Delete "+title+" from this computer?"
	switch {
	case shared && program.GetDefault():
		about, question = "Skip in this profile, keep for other profiles", "Skip "+title+" in this profile? Other profiles still use it."
	case shared:
		about, question = "Stop using in this profile, keep for other profiles", "Stop using "+title+" in this profile? Other profiles still use it."
	case program.GetPython():
		about, question = "Delete Python packages", "Delete the Python packages for "+title+"?"
	case program.GetDefault() && installed(program):
		about = "Uninstall and skip in future profile installs"
	case program.GetDefault():
		about, question = "Skip in future profile installs", "Skip "+title+" in future installs for this profile?"
	}
	return &job{title: "Remove", about: about, verb: "remove",
		run: func(l *cards.List) tea.Cmd {
			l.Confirm(cards.Question{Text: question, Verb: "Remove", Deletes: !shared && installed(program)}, func() tea.Cmd {
				return p.job("Removing "+title, func(t *packagesv1.Terminal) (Stream, error) {
					return p.service.Remove(p.kit.Env.Ctx, &packagesv1.RemoveRequest{Profile: p.profile, Terminal: t, Names: []string{name}})
				})
			})
			return nil
		}}
}

// updateOne checks for a newer version of a program and prompts to install it.
func (p *page) updateOne(l *cards.List, name string) tea.Cmd {
	p.hub.Busy("Checking for updates to " + name + "...")
	return tui.Async(func() func() tea.Cmd {
		reply, err := p.service.Updates(p.kit.Env.Ctx, &packagesv1.UpdatesRequest{Profile: p.profile, Names: []string{name}})
		return func() tea.Cmd {
			p.hub.Quiet()
			if err != nil {
				return p.hub.Fail(lang.Reason(err))
			}
			for _, newer := range reply.GetPrograms() {
				if newer.GetFailure() != "" {
					return p.hub.Fail("Could not check updates for " + name + ". " + strs.Full(newer.GetFailure()))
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

// updateSet prompts for confirmation and updates a Python package set.
func (p *page) updateSet(l *cards.List, name, title string) tea.Cmd {
	l.Confirm(cards.Question{Text: "Update Python packages for " + title + " across all profiles?",
		Verb: "Update"}, func() tea.Cmd {
		return p.job("Updating "+title, func(t *packagesv1.Terminal) (Stream, error) {
			return p.service.Update(p.kit.Env.Ctx, &packagesv1.UpdateRequest{Profile: p.profile, Terminal: t, Names: []string{name}})
		})
	})
	return nil
}

// move returns a short description of a planned program update.
func move(newer *packagesv1.Newer) string {
	switch name := newer.GetName(); {
	case newer.GetRebuilt():
		return "refresh downloads for " + name + " " + newer.GetNewest()
	case newer.GetPinned() == "":
		return "pin " + name + " at " + newer.GetNewest()
	default:
		return "update " + name + " from " + newer.GetPinned() + " to " + newer.GetNewest()
	}
}

// pin prompts for a version string and pins the program to it.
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
				return "Version cannot contain spaces."
			}
			return ""
		}}
	return p.kit.Ask(p.hub, "Pin", field, "Pin", func(version string) tea.Cmd {
		return p.job("Pinning "+name, func(t *packagesv1.Terminal) (Stream, error) {
			return p.service.Pin(p.kit.Env.Ctx, &packagesv1.PinRequest{Profile: p.profile, Terminal: t, Name: name, Version: version})
		})
	})
}
