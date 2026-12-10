package app

import (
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

// Group headings for global actions and profile settings.
const (
	upkeepGroup  = "Upkeep"
	optionsGroup = "Options"
)

// row represents a single entry on the Programs screen.
type row struct {
	program  *packagesv1.Program
	job      *job
	setting  *configv1.Setting
	advanced bool
}

// group returns the section heading for the row.
func (r row) group() string {
	switch {
	case r.program != nil:
		return r.program.GetFeature()
	case r.job != nil:
		return upkeepGroup
	}
	return optionsGroup
}

// job defines an action row with a title, description, and button label.
type job struct {
	title, about, verb string
	run                func(l *cards.List) tea.Cmd
}

// open displays the Programs screen, loads programs and options, and optionally opens a specific program.
func (p *page) open(argument string) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Programs",
		Glyph:   t.Glyphs.Tools,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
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
		Detail: func(i int) []string { return p.detail(p.rows[i]) },
		Facts: func(i int) []render.Fact {
			if program := p.rows[i].program; program != nil {
				return programFacts(program)
			}
			return p.options.Facts(p.rows[i].setting)
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "") },
		Free:  map[string]bool{"hub.refresh": true},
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

// same reuses the previous cell slice when unchanged so the list skips re-filtering and layout.
func same[R comparable](rows, before []R, cells, was [][]string) [][]string {
	if was != nil && slices.Equal(rows, before) && slices.EqualFunc(cells, was, func(a, b []string) bool { return slices.Equal(a, b) }) {
		return was
	}
	return cells
}

// opened opens the detail page for name, or shows an error if not found.
func (p *page) opened(name string) tea.Cmd {
	if p.program(name) == nil {
		return p.hub.Fail("Unknown program: " + name + ".")
	}
	return p.programPage(name)
}

// order builds the flat list of rows grouped by feature, upkeep, and options.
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

// installed reports whether a program is present on disk.
func installed(program *packagesv1.Program) bool {
	switch program.GetState() {
	case packagesv1.State_STATE_CURRENT, packagesv1.State_STATE_OUTDATED, packagesv1.State_STATE_BROKEN:
		return true
	}
	return false
}

// state returns a short status label for a program.
func state(program *packagesv1.Program, t theme.Theme) string {
	switch program.GetState() {
	case packagesv1.State_STATE_UNSUPPORTED:
		return render.Dim("Unavailable", t)
	case packagesv1.State_STATE_BROKEN:
		return render.Bad("Broken", t)
	case packagesv1.State_STATE_OUTDATED:
		return render.Warm("Outdated", t)
	case packagesv1.State_STATE_CURRENT:
		return "Installed"
	}
	switch {
	case program.GetRemoved():
		return render.Dim("Removed", t)
	case !program.GetOptional() && !program.GetPython():
		return render.Warm("Missing", t)
	}
	return render.Dim("Available", t)
}

// detail returns actionable status or warning lines for a program.
func detail(program *packagesv1.Program, t theme.Theme) []string {
	switch program.GetState() {
	case packagesv1.State_STATE_UNSUPPORTED:
		if why := strs.Full(program.GetUnsupported()); why != "" {
			return []string{render.Dim(why, t)}
		}
	case packagesv1.State_STATE_BROKEN:
		return []string{"Broken installation. Run Check to repair."}
	case packagesv1.State_STATE_OUTDATED:
		return []string{"Older than expected. Run Install to update."}
	case packagesv1.State_STATE_CURRENT:
		if program.GetRemoved() && program.GetShared() {
			return []string{render.Dim("Removed from this profile, still used by other profiles.", t)}
		}
		if program.GetShared() && !program.GetUsed() {
			return []string{render.Dim("Installed for other profiles.", t)}
		}
		return nil
	default:
		switch {
		case !program.GetPython() && program.GetPinned() == "":
			return []string{"Pin a version to install."}
		case program.GetRemoved():
			return []string{"Removed from this profile."}
		case !program.GetOptional():
			return []string{"Required. Run Install."}
		}
	}
	return nil
}

// programFacts returns high-signal facts about what uses the program.
func programFacts(program *packagesv1.Program) []render.Fact {
	needed := strs.And(program.GetNeededBy())
	if needed == "" {
		return nil
	}
	return []render.Fact{{Label: "Needed by", Value: needed}}
}

// detail returns detail lines for the selected row.
func (p *page) detail(r row) []string {
	switch {
	case r.program != nil:
		return detail(r.program, p.kit.Env.Theme)
	case r.setting != nil:
		return p.options.Detail(r.setting)
	}
	return nil
}

// use executes the primary action for the selected row.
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

// jobs returns the global upkeep action rows.
func (p *page) jobs() []*job {
	return []*job{
		{title: "Install", about: "Install required programs and enabled profile defaults", verb: "install",
			run: func(*cards.List) tea.Cmd { return p.install("Installing") }},
		{title: "Check", about: "Verify installed programs and reinstall any that are broken", verb: "check",
			run: func(*cards.List) tea.Cmd {
				return p.job("Checking", func(t *packagesv1.Terminal) (Stream, error) {
					return p.service.Check(p.kit.Env.Ctx, &packagesv1.CheckRequest{Profile: p.profile, Terminal: t})
				})
			}},
		{title: "Updates", about: "See which programs have newer versions, then update them", verb: "open",
			run: func(*cards.List) tea.Cmd { return p.updatesPage() }},
		{title: "Clean", about: "Remove unused downloads and old Python environments", verb: "clean",
			run: func(l *cards.List) tea.Cmd {
				l.Confirm(cards.Question{Text: "Delete unused downloads and old Python environments?", Verb: "Delete", Deletes: true}, func() tea.Cmd {
					return p.job("Cleaning", func(t *packagesv1.Terminal) (Stream, error) {
						return p.service.Clean(p.kit.Env.Ctx, &packagesv1.CleanRequest{Profile: p.profile, Terminal: t})
					})
				})
				return nil
			}},
		{title: "Variables", about: "Environment variables for running the installed programs", verb: "show",
			run: func(*cards.List) tea.Cmd { return p.variables("Variables", nil) }},
		{title: "History", about: "Past installs, checks, and updates for this profile", verb: "open",
			run: func(*cards.List) tea.Cmd { return p.history() }},
	}
}
