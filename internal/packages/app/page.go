package app

import (
	"cmp"
	"fmt"
	"slices"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	packagesconfig "github.com/nickheyer/icebath/v2/internal/packages/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	packagesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/packages/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Headings of the page besides the features of the programs
const (
	upkeepGroup  = "Upkeep"
	optionsGroup = "Options"
)

// Row of the page: a program, a job over every program, an option or the row of the advanced options
type row struct {
	program  *packagesv1.Program
	job      *job
	setting  *configv1.Setting
	advanced bool
}

// Heading the row is listed under: the feature of its program, else upkeep or the options
func (r row) group() string {
	switch {
	case r.program != nil:
		return r.program.GetFeature()
	case r.job != nil:
		return upkeepGroup
	}
	return optionsGroup
}

// Something a row does: its one word, what it does and the word on its button
type job struct {
	title, about, verb string
	run                func(l *cards.List) tea.Cmd
}

// Shows the page, then reads the programs and the options; an argument opens the page of that program
func (p *page) open(argument string) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Programs",
		Glyph:   t.Glyphs.Tools,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Search:  "Search programs",
		Intro: func() []string {
			return []string{"Programs icebath downloads for its features, kept apart from the ones you install. Every profile of this computer runs the " +
				"same copy of each, at the version pinned for all of them."}
		},
		Columns: configapp.Columns,
		Rows: func() [][]string {
			rows := p.order()
			cells := make([][]string, len(rows))
			for i, r := range rows {
				cells[i] = p.cells(r)
			}
			p.shown, p.rows = same(rows, p.rows, cells, p.shown), rows
			return p.shown
		},
		Group: func(i int) string { return p.rows[i].group() },
		Words: func(i int) string {
			if program := p.rows[i].program; program != nil {
				return program.GetName() + " " + program.GetAbout()
			}
			if j := p.rows[i].job; j != nil {
				return j.about
			}
			return ""
		},
		Detail: func(i int) []string { return p.detail(p.rows[i], p.list.Cut(i, 2)) },
		Empty:  func() string { return tui.Waiting(p.loaded, p.err, "") },
		Free:   map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			switch r := p.rows[i]; {
			case r.setting != nil:
				return p.options.Hints(r.setting)
			case r.job != nil:
				return []wm.Hint{{Action: "hub.use", Label: r.job.verb}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd { return p.use(l, p.rows[i]) },
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if setting := p.rows[i].setting; setting != nil {
					return p.options.Reset(l, setting)
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return p.load(true, nil) },
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.options = configapp.NewRows(p.kit, p.hub, p.settings, p.profile)
	p.options.Watch(p.list)
	p.views.Add(p.list)
	var then func() tea.Cmd
	if argument != "" {
		then = func() tea.Cmd { return p.opened(argument) }
	}
	return tea.Batch(cmd, p.load(true, then))
}

// Cells of rows as made now, or those made before when the rows are the same and their cells read the same: the very slice handed back
// again tells a list that nothing it shows changed, so it sifts, measures and asks for the panes of its rows nothing again
func same[R comparable](rows, before []R, cells, was [][]string) [][]string {
	if was != nil && slices.Equal(rows, before) && slices.EqualFunc(cells, was, func(a, b []string) bool { return slices.Equal(a, b) }) {
		return was
	}
	return cells
}

// Opens the page of the program the argument names, saying so when there is none of that name
func (p *page) opened(name string) tea.Cmd {
	if p.program(name) == nil {
		return p.hub.Fail("No feature of icebath needs a program called " + name + ".")
	}
	return p.programPage(name)
}

// Rows: the programs under their features, then the jobs over every program and the options
func (p *page) order() []row {
	if !p.loaded || p.err != nil {
		return nil
	}
	var rows []row
	for _, program := range p.programs {
		rows = append(rows, row{program: program})
	}
	if p.upkeep == nil {
		p.upkeep = p.jobs()
	}
	for _, j := range p.upkeep {
		rows = append(rows, row{job: j})
	}
	everyday, _ := p.options.Own(packagesconfig.Key)
	for _, setting := range everyday {
		rows = append(rows, row{setting: setting})
	}
	if _, _, apart := p.options.OwnAdvanced(packagesconfig.Key); apart {
		rows = append(rows, row{advanced: true})
	} else {
		_, rare := p.options.Own(packagesconfig.Key)
		for _, setting := range rare {
			rows = append(rows, row{setting: setting})
		}
	}
	return rows
}

func (p *page) cells(r row) []string {
	switch {
	case r.program != nil:
		return []string{r.program.GetTitle(), state(r.program, p.kit.Env.Theme), r.program.GetAbout()}
	case r.job != nil:
		return []string{r.job.title, "", r.job.about}
	case r.setting != nil:
		return p.options.Cells(r.setting)
	}
	cells, _, _ := p.options.OwnAdvanced(packagesconfig.Key)
	return cells
}

// Whether a program stands installed, at its pin or not, broken or not
func installed(program *packagesv1.Program) bool {
	switch program.GetState() {
	case packagesv1.State_STATE_CURRENT, packagesv1.State_STATE_OUTDATED, packagesv1.State_STATE_BROKEN:
		return true
	}
	return false
}

// How a program stands, in a word or its version
func state(program *packagesv1.Program, t theme.Theme) string {
	switch program.GetState() {
	case packagesv1.State_STATE_UNSUPPORTED:
		return render.Dim("Unavailable", t)
	case packagesv1.State_STATE_BROKEN:
		return render.Bad("Broken", t)
	case packagesv1.State_STATE_OUTDATED:
		return render.Warm("Outdated", t)
	case packagesv1.State_STATE_CURRENT:
		if program.GetPython() {
			return "Installed"
		}
		return cmp.Or(program.GetVersion(), "Installed")
	}
	switch {
	case program.GetRemoved():
		return render.Dim("Removed", t)
	case !program.GetOptional() && !program.GetPython():
		return render.Warm("Missing", t)
	}
	return render.Dim("Available", t)
}

// Lines about a program: what it does, how it stands, what the profile chose of it, and what needs it
func detail(program *packagesv1.Program, t theme.Theme) []string {
	lines := []string{program.GetAbout() + "."}
	version, pinned, build := program.GetVersion(), program.GetPinned(), program.GetBuild()
	switch program.GetState() {
	case packagesv1.State_STATE_UNSUPPORTED:
		return append(lines, render.Dim(strs.Full(program.GetUnsupported()), t))
	case packagesv1.State_STATE_BROKEN:
		lines = append(lines, "Its files are gone or no longer run. Check installs it again.")
	case packagesv1.State_STATE_OUTDATED:
		if program.GetPython() {
			lines = append(lines, "It was installed with older versions than icebath pins now.")
		} else {
			lines = append(lines, fmt.Sprintf("Version %s is installed, and %s is pinned.", version, pinned))
		}
	case packagesv1.State_STATE_CURRENT:
		switch {
		case program.GetPython():
			lines = append(lines, "Installed.")
		case build != "" && pinned != build:
			lines = append(lines, fmt.Sprintf("Version %s is installed. You pinned it, and this build of icebath comes with %s.", version, build))
		default:
			lines = append(lines, "Version "+version+" is installed.")
		}
	default:
		switch {
		case !program.GetPython() && pinned == "":
			lines = append(lines, "No version of it is pinned, so it installs once you pin one.")
		case program.GetRemoved():
			lines = append(lines, "You removed it from this profile, so its installs skip it.")
		case program.GetPython():
			lines = append(lines, "Not installed. Its feature works once it is.")
		case !program.GetOptional():
			lines = append(lines, "icebath needs it. Install installs it.")
		case program.GetDefault():
			lines = append(lines, "Install installs it with the others.")
		default:
			lines = append(lines, "A feature installs it the first time it needs it.")
		}
	}
	if program.GetUpdated() {
		lines = append(lines, "Its Python packages are newer than the ones this build of icebath pins.")
	}
	if installed(program) {
		switch {
		case program.GetRemoved() && program.GetShared():
			lines = append(lines, "You removed it from this profile, so its installs skip it. Other profiles use it, so it stays on this computer.")
		case program.GetShared() && program.GetUsed():
			lines = append(lines, render.Dim("Other profiles use it too.", t))
		case program.GetShared():
			lines = append(lines, render.Dim("Other profiles use it. This profile does not.", t))
		}
	}
	if needed := program.GetNeededBy(); len(needed) > 0 {
		verb := "needs"
		if len(needed) > 1 {
			verb = "need"
		}
		lines = append(lines, render.Dim(strs.And(needed)+" "+verb+" it.", t))
	}
	return lines
}

// Lines under the rows about the row in hand
func (p *page) detail(r row, cut bool) []string {
	switch {
	case r.program != nil:
		return detail(r.program, p.kit.Env.Theme)
	case r.job != nil:
		return []string{r.job.about + "."}
	case r.setting != nil:
		return p.options.Detail(r.setting, cut)
	}
	return []string{"Settings of Programs that few people change."}
}

// Opens a program's page, runs a job, changes an option or opens the advanced options
func (p *page) use(l *cards.List, r row) tea.Cmd {
	switch {
	case r.program != nil:
		return p.programPage(r.program.GetName())
	case r.job != nil:
		return r.job.run(l)
	case r.setting != nil:
		return p.options.Change(r.setting)
	}
	_, open, _ := p.options.OwnAdvanced(packagesconfig.Key)
	return open()
}

// Jobs over every program, on the page itself
func (p *page) jobs() []*job {
	return []*job{
		{title: "Install", about: "Install the programs icebath needs and the defaults this profile kept", verb: "install",
			run: func(*cards.List) tea.Cmd { return p.install("Installing") }},
		{title: "Check", about: "Make sure every installed program works, installing again what does not", verb: "check",
			run: func(*cards.List) tea.Cmd {
				return p.job("Checking", func(t *packagesv1.Terminal) (Stream, error) {
					return p.service.Check(p.kit.Env.Ctx, &packagesv1.CheckRequest{Profile: p.profile, Terminal: t})
				})
			}},
		{title: "Updates", about: "See which programs have newer versions, then update them", verb: "open",
			run: func(*cards.List) tea.Cmd { return p.updatesPage() }},
		{title: "Clean", about: "Delete downloads that nothing uses", verb: "clean",
			run: func(l *cards.List) tea.Cmd {
				l.Confirm(cards.Question{Text: "Delete the downloads and old Python environments that nothing uses?", Verb: "Delete", Deletes: true}, func() tea.Cmd {
					return p.job("Cleaning", func(t *packagesv1.Terminal) (Stream, error) {
						return p.service.Clean(p.kit.Env.Ctx, &packagesv1.CleanRequest{Profile: p.profile, Terminal: t})
					})
				})
				return nil
			}},
		{title: "Variables", about: "What other programs need to run the installed ones", verb: "show",
			run: func(*cards.List) tea.Cmd { return p.variables("Variables", nil) }},
		{title: "History", about: "What the installs, checks and updates of this profile did", verb: "open",
			run: func(*cards.List) tea.Cmd { return p.history() }},
	}
}
