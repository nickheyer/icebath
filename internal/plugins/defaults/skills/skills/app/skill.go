package app

import (
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	packagesapp "github.com/nickheyer/icebath/v2/internal/packages/app"
	"github.com/nickheyer/icebath/v2/internal/skills"
	packagesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/packages/v1"
	skillsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Opens the page of a category over the page of the area: how many of its skills are on as its first line, then one switch per skill,
// enter opening the skill's page and t turning it on or off, then the switches of the whole category, in every app and in each app alone
func (s *screen) categoryPage(name string) tea.Cmd {
	t := s.kit.Env.Theme
	title := name
	if category := s.category(name); category != nil {
		title = category.GetTitle()
	}
	var shown []*skillsv1.Skill
	var every []*act
	// Cells as last made, for the reading of the skills and the theme they were made for, handed back as the very cells until either moves
	var made cached
	var view *cards.List
	view = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   title,
		Glyph:   t.Glyphs.Ext,
		Key:     Screen + ":category:" + name,
		Context: context,
		Shared:  []string{cards.HubContext},
		Primary: "hub.use",
		// The frame's trailer counts the category's skills that are on, so turning skills on or off moves nothing.
		Status: func() string {
			if category := s.category(name); category != nil {
				return categoryStatus(category)
			}
			return ""
		},
		Columns: configapp.Columns,
		Rows: func() [][]string {
			if look := s.kit.Env.Theme.ID(); !made.ok || made.gen != s.gen || made.look != look {
				shown = s.skillsOf(name)
				every = s.turnEvery(shown)
				cells := make([][]string, len(shown), len(shown)+len(every))
				for i, skill := range shown {
					cells[i] = []string{skill.GetName(), "", skillState(skill.GetShown(), t)}
				}
				for _, a := range every {
					cells = append(cells, []string{a.title, "", ""})
				}
				made = cached{ok: true, gen: s.gen, look: look, cells: cells}
			}
			return made.cells
		},
		Group: func(i int) string {
			if i >= len(shown) {
				return "Every skill"
			}
			return ""
		},
		Detail: func(i int) []string {
			switch {
			case i < 0:
				return nil
			case i >= len(shown):
				return []string{every[i-len(shown)].about}
			}
			return []string{described(shown[i].GetDescription())}
		},
		Empty: func() string { return "No skills yet." },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch {
			case i < 0:
				return nil
			case i >= len(shown):
				return []wm.Hint{{Action: "hub.use", Label: every[i-len(shown)].verb}}
			}
			return s.switchHints(shown[i])
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				if i >= len(shown) {
					return every[i-len(shown)].run(l)
				}
				return s.skillPage(shown[i].GetName())
			},
			"skills.turn": func(l *cards.List, i int) tea.Cmd {
				switch {
				case i < 0:
					return nil
				case i >= len(shown):
					return every[i-len(shown)].run(l)
				}
				return s.turn(shown[i])
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(shown) || shown[i].GetSource() != "hub" {
					return nil
				}
				return s.uninstall(l, shown[i])
			},
		},
	})
	view.ToggleDetail()
	s.views.Add(view)
	return s.hub.Push(view)
}

// categoryStatus returns the category page's trailer: how many of the category's skills are on.
func categoryStatus(category *skillsv1.Category) string {
	switch on, total := category.GetOn(), category.GetTotal(); {
	case total == 1 && on == 1:
		return "Its one skill is on"
	case total == 1:
		return "Its one skill is off"
	case on == total:
		return fmt.Sprintf("All %d skills on", total)
	case on == 0:
		return fmt.Sprintf("All %d skills off", total)
	default:
		return fmt.Sprintf("%d of %d skills on", on, total)
	}
}

// Buttons of a skill's row: open, then its switch, or what keeps it on, then uninstall for one from the hub
func (s *screen) switchHints(skill *skillsv1.Skill) []wm.Hint {
	hints := []wm.Hint{{Action: "hub.use", Label: "open"}}
	switch {
	case skill.GetEssential():
		hints = append(hints, wm.Hint{Label: "always on"})
	case skill.GetEnabled() && !slices.Contains(skill.GetDisabledOn(), surface):
		hints = append(hints, wm.Hint{Action: "skills.turn", Label: "disable"})
	default:
		hints = append(hints, wm.Hint{Action: "skills.turn", Label: "enable"})
	}
	if skill.GetSource() == "hub" {
		hints = append(hints, wm.Hint{Action: "hub.remove", Label: "uninstall"})
	}
	return hints
}

// The switch of a skill's row, which does what the state the row shows asks for: a skill that is off in this app alone comes back on here,
// and any other goes on or off in every app
func (s *screen) turn(skill *skillsv1.Skill) tea.Cmd {
	switch {
	case skill.GetEssential():
		return s.hub.Fail(skill.GetName() + " stays enabled, because the agent's instructions mention it.")
	case skill.GetEnabled() && slices.Contains(skill.GetDisabledOn(), surface):
		return s.toggle(skill, surface)
	}
	return s.toggle(skill, "")
}

// Turns a skill on or off for every app, or for one app alone, through the one function that does it, saying what it says
func (s *screen) toggle(skill *skillsv1.Skill, where string) tea.Cmd {
	if skill == nil {
		return nil
	}
	on := !skill.GetEnabled()
	if where != "" {
		on = slices.Contains(skill.GetDisabledOn(), where)
	}
	return s.switchSkills([]string{skill.GetName()}, on, where)
}

// Turns the skills named on or off, in every app or in the one named alone, saying what the service says it did
func (s *screen) switchSkills(names []string, on bool, where string) tea.Cmd {
	s.hub.Busy("Saving...")
	request := &skillsv1.ToggleRequest{Scope: s.scope(), Names: names, Enabled: on, Surface: where}
	return tui.Call(s.hub, func() (*skillsv1.ToggleResponse, error) {
		return s.service.Toggle(s.kit.Env.Ctx, request)
	}, func(response *skillsv1.ToggleResponse) tea.Cmd {
		// The note of the work in flight stays until the rows show what it did
		return tea.Batch(s.read(func() tea.Cmd { return s.hub.Done(response.GetSaid()) }), s.options.Load(nil))
	})
}

// The switches of every skill of a category: in every app, off while each of them that can be turned off is on, otherwise on. Then in each
// app alone, this one first, for those of them on in every app, off while each of those is on there, otherwise on. None when every one is
// always on
func (s *screen) turnEvery(list []*skillsv1.Skill) []*act {
	var names, enabled []string
	for _, skill := range list {
		switch {
		case skill.GetEssential():
		case skill.GetEnabled():
			names, enabled = append(names, skill.GetName()), append(enabled, skill.GetName())
		default:
			names = append(names, skill.GetName())
		}
	}
	if len(names) == 0 {
		return nil
	}
	out := []*act{{title: "Disable all", about: "The agent is offered none of these skills, in any app. Those always on stay on.", verb: "disable",
		run: func(*cards.List) tea.Cmd { return s.switchSkills(names, false, "") }}}
	if len(enabled) < len(names) {
		out[0] = &act{title: "Enable all", about: "The agent is offered every one of these skills again.", verb: "enable",
			run: func(*cards.List) tea.Cmd { return s.switchSkills(names, true, "") }}
	}
	if len(enabled) == 0 {
		return out
	}
	everywhere := make(map[string]bool, len(enabled))
	for _, name := range enabled {
		everywhere[name] = true
	}
	for _, p := range s.places() {
		on := !slices.ContainsFunc(list, func(skill *skillsv1.Skill) bool {
			return everywhere[skill.GetName()] && slices.Contains(skill.GetDisabledOn(), p.app)
		})
		who := strings.TrimPrefix(p.where, "in ")
		a := &act{title: "Turn all off " + p.where, about: "Only " + who + " stops offering these skills. The other apps keep them.", verb: "disable",
			run: func(*cards.List) tea.Cmd { return s.switchSkills(enabled, false, p.app) }}
		if !on {
			a = &act{title: "Turn all on " + p.where, about: strs.Capital(who) + " offers these skills again.", verb: "enable",
				run: func(*cards.List) tea.Cmd { return s.switchSkills(enabled, true, p.app) }}
		}
		out = append(out, a)
	}
	return out
}

// An app skills are turned on and off in alone, and the words that place something in it
type place struct{ app, where string }

// The apps skills are turned on and off in alone, each by the words that place something in it: this one first, then the others
func (s *screen) places() []place {
	var out []place
	for _, known := range s.state.GetSurfaces() {
		if known.GetName() == surface {
			out = append([]place{{app: surface, where: "in this app"}}, out...)
			continue
		}
		out = append(out, place{app: known.GetName(), where: "in the " + strings.ToLower(known.GetTitle())})
	}
	return out
}

// Row of a skill's page: something done to it
type deed struct {
	title, about, verb string
	opens              bool
	run                func(l *cards.List) tea.Cmd
}

// skillPage opens a skill's page: its About row, with its state and origin in the detail pane, then turning it on or off, reading it,
// installing what its scripts need, turning it on or off in a single app, and the acts that its source allows: comparing and resetting
// your changes, updating, scanning, restoring, publishing and uninstalling.
func (s *screen) skillPage(name string) tea.Cmd {
	t := s.kit.Env.Theme
	var shown []deed
	// Cells as last made, for the reading of the skills and the theme they were made for, handed back as the very cells until either moves
	var made cached
	var view *cards.List
	view = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   name,
		Glyph:   t.Glyphs.Ext,
		Key:     Screen + ":skill:" + name,
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: configapp.Columns,
		Rows: func() [][]string {
			if look := s.kit.Env.Theme.ID(); !made.ok || made.gen != s.gen || made.look != look {
				shown = s.deeds(name)
				if skill := s.skill(name); skill != nil {
					// The About row runs nothing, and its detail pane shows the skill's state and facts.
					shown = append([]deed{{title: "About", about: skill.GetShown()}}, shown...)
				}
				cells := make([][]string, len(shown))
				for i, d := range shown {
					mark := ""
					if d.opens {
						mark = render.Dim(t.Glyphs.Forward, t)
					}
					cells[i] = []string{d.title, mark, ""}
					if d.run == nil {
						cells[i][2] = d.about
					}
				}
				made = cached{ok: true, gen: s.gen, look: look, cells: cells}
			}
			return made.cells
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(shown) {
				return nil
			}
			if shown[i].run == nil {
				if skill := s.skill(name); skill != nil {
					return s.skillState(skill)
				}
				return nil
			}
			return []string{shown[i].about}
		},
		Empty: func() string { return "There is no skill " + name + " now." },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) || shown[i].run == nil {
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: shown[i].verb}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(shown) || shown[i].run == nil {
					return nil
				}
				return shown[i].run(l)
			},
		},
	})
	view.ToggleDetail()
	s.views.Add(view)
	return s.hub.Push(view)
}

// The state of a skill as a sentence, then where it comes from, its slash command, how it was used and what holds it
func (s *screen) skillState(skill *skillsv1.Skill) []string {
	var said string
	switch skill.GetShown() {
	case "Always on":
		said = "Always on, because the agent's instructions point at it."
	case "Off":
		said = "Off, so the agent is never offered it."
	case "Off in this app":
		said = "Off in this app. Other apps still offer it to the agent."
	default:
		said = "On."
		if away := s.offIn(skill); away != "" {
			said = "On here, and off in the " + away + "."
		}
	}
	return append([]string{said}, s.facts(skill)...)
}

// The apps besides this one a skill is turned off in alone, by what a user calls them
func (s *screen) offIn(skill *skillsv1.Skill) string {
	var titles []string
	for _, known := range s.state.GetSurfaces() {
		if known.GetName() != surface && slices.Contains(skill.GetDisabledOn(), known.GetName()) {
			titles = append(titles, strings.ToLower(known.GetTitle()))
		}
	}
	return strs.And(titles)
}

// How far the skill hub trusts a skill, in words
var trustWords = map[string]string{"builtin": "Official", "trusted": "Trusted", "community": "Community"}

// Where a skill comes from, in a sentence
func origin(skill *skillsv1.Skill) string {
	switch skill.GetSource() {
	case "builtin":
		if skill.GetModified() {
			return "Comes with icebath. You changed it, so updates leave it alone."
		}
		return "Comes with icebath."
	case "hub":
		if trust := trustWords[skill.GetTrust()]; trust != "" {
			return "Installed from the skill hub. " + trust + "."
		}
		return "Installed from the skill hub."
	case "local":
		return "Your own skill."
	case "project":
		return "Comes with this project."
	case "create_dir":
		return "Made in your folder of new skills."
	case "external":
		return "From one of your extra folders."
	case "plugin":
		return "Comes with a plugin."
	}
	return "From " + skill.GetSource() + "."
}

// Facts of a skill under its state: where it comes from, its slash command, how it was used, what holds it, and its file
func (s *screen) facts(skill *skillsv1.Skill) []string {
	t := s.kit.Env.Theme
	lines := []string{render.Dim(origin(skill), t)}
	if command := skill.GetCommand(); command != "" {
		lines = append(lines, render.Dim("Its slash command is /"+command+".", t))
	} else if note := skill.GetCommandNote(); note != "" {
		lines = append(lines, render.Warm(note+".", t))
	}
	if usage := used(skill); usage != "" {
		lines = append(lines, render.Dim(usage, t))
	}
	if skill.GetPinned() {
		lines = append(lines, render.Dim("Pinned, so it is never put away as unused.", t))
	}
	if skill.GetLocked() {
		lines = append(lines, render.Dim("Locked, so the agent can't change it.", t))
	}
	switch skill.GetState() {
	case "stale":
		lines = append(lines, render.Warm("Not used for a long time.", t))
	case "archived":
		lines = append(lines, render.Warm("Put away as unused.", t))
	}
	lines = append(lines, s.python(skill)...)
	return append(lines, render.Dim("Its file is "+skill.GetPath()+".", t))
}

// How a skill was used, read and changed, the counts that are not none, and when last: empty for a skill never used
func used(skill *skillsv1.Skill) string {
	var parts []string
	for _, count := range []struct {
		verb string
		n    int64
	}{{"used", skill.GetUseCount()}, {"read", skill.GetViewCount()}, {"changed", skill.GetPatchCount()}} {
		if count.n > 0 {
			parts = append(parts, count.verb+" "+strs.Count(int(count.n), "time"))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	said := strs.Capital(strs.And(parts)) + "."
	if last := skill.GetLastActivity(); last != nil {
		if when := render.On(last.AsTime()); when != "" {
			said += " Last " + when + "."
		}
	}
	return said
}

// Titles of Python sets, as a user lists them
func setTitles(sets []*skillsv1.PythonSet) string {
	titles := make([]string, len(sets))
	for i, set := range sets {
		titles[i] = set.GetTitle()
	}
	return strs.And(titles)
}

// How the Python sets a skill's scripts need stand, one line each: installed, missing, unable to be installed here, or out of reach of
// commands that run elsewhere
func (s *screen) python(skill *skillsv1.Skill) []string {
	t := s.kit.Env.Theme
	sets := skill.GetPythonSets()
	if remote := s.state.GetRemote(); remote != "" && len(sets) > 0 {
		it := "it"
		if len(sets) > 1 {
			it = "them"
		}
		return []string{render.Dim("Its scripts need "+setTitles(sets)+". Commands run on "+remote+", so set "+it+" up there following the skill's instructions.", t)}
	}
	var lines []string
	for _, set := range sets {
		switch {
		case set.GetUnsupported() != "":
			lines = append(lines, render.Warm("Its scripts need "+set.GetTitle()+", which can't be installed on this computer: "+strs.Full(set.GetUnsupported()), t))
		case set.GetInstalled():
			lines = append(lines, render.Dim("Its scripts need "+set.GetTitle()+", which is installed.", t))
		default:
			lines = append(lines, render.Warm("Its scripts need "+set.GetTitle()+", which is not installed.", t))
		}
	}
	return lines
}

// Python sets of a skill's scripts that are missing and can be installed here, none while commands run elsewhere
func (s *screen) missingPython(skill *skillsv1.Skill) []*skillsv1.PythonSet {
	if s.state.GetRemote() != "" {
		return nil
	}
	var out []*skillsv1.PythonSet
	for _, set := range skill.GetPythonSets() {
		if !set.GetInstalled() && set.GetUnsupported() == "" {
			out = append(out, set)
		}
	}
	return out
}

// Installs the Python sets a skill's scripts need, on the computer the server runs on, as Programs installs them, on a job page carried on
// to its end when the page is closed. The skills are read again once it ends
func (s *screen) installPython(sets []*skillsv1.PythonSet) tea.Cmd {
	names := make([]string, len(sets))
	for i, set := range sets {
		names[i] = set.GetName()
	}
	titles := setTitles(sets)
	request := &packagesv1.InstallRequest{Profile: s.profile, Terminal: packagesapp.Terminal(s.kit), Names: names}
	return s.kit.Job(s.hub, "Installing "+titles, func(out tui.Output) tui.Outcome {
		stream, err := s.packages.Install(s.kit.Env.Ctx, request)
		if err != nil {
			return tui.Outcome{Err: err}
		}
		outcome := packagesapp.Follow(out, stream)
		if outcome.Err == nil && !outcome.Problems {
			outcome.Note = "Installed " + titles + "."
		}
		return outcome
	}, s.reload)
}

// What can be done to a skill as it stands now
func (s *screen) deeds(name string) []deed {
	skill := s.skill(name)
	if skill == nil {
		return nil
	}
	var out []deed
	if !skill.GetEssential() {
		turn := deed{"Disable", "The agent is never offered it, in any app.", "disable", false, func(*cards.List) tea.Cmd { return s.toggle(s.skill(name), "") }}
		if !skill.GetEnabled() {
			turn = deed{"Enable", "The agent is offered it again.", "enable", false, func(*cards.List) tea.Cmd { return s.toggle(s.skill(name), "") }}
		}
		out = append(out, turn)
	}
	out = append(out, deed{"Read", "Shows its instructions and files.", "read", true, func(*cards.List) tea.Cmd { return s.readSkill(name) }})
	if missing := s.missingPython(skill); len(missing) > 0 {
		out = append(out, deed{"Install " + setTitles(missing), "Downloads what its scripts need onto this computer.", "install", false,
			func(*cards.List) tea.Cmd { return s.installPython(missing) }})
	}
	if skill.GetEnabled() && !skill.GetEssential() {
		out = append(out, s.apps(name, skill)...)
	}
	switch skill.GetSource() {
	case "builtin":
		if skill.GetModified() {
			out = append(out, deed{"Compare", "How your copy differs from the copy icebath comes with.", "open", true,
				func(*cards.List) tea.Cmd { return s.diff(name) }})
		}
		out = append(out, deed{"Reset", "Takes updates again, or puts back the copy icebath comes with.", "reset", true,
			func(l *cards.List) tea.Cmd { return s.reset(l, name) }})
	case "local", "create_dir":
		out = append(out, deed{"Publish", "Shares it with others, on GitHub or ClawHub.", "publish", true,
			func(*cards.List) tea.Cmd { return s.publish(s.skill(name)) }})
	case "hub":
		out = append(out, deed{"Update", "Gets its newest version, keeping it as it is if you changed it.", "update", false,
			func(*cards.List) tea.Cmd { return s.update(name, false, s.reload) }},
			deed{"Update over your changes", "Gets its newest version, replacing changes you made to it.", "update", false,
				func(*cards.List) tea.Cmd { return s.update(name, true, s.reload) }},
			deed{"Scan", "Looks for danger in it again, its Python code too.", "scan", false, func(*cards.List) tea.Cmd { return s.audit(name) }})
		if skill.GetTrust() == "builtin" {
			out = append(out, deed{"Restore", "Puts the official copy back, keeping yours aside.", "restore", false,
				func(*cards.List) tea.Cmd { return s.repair(name, true) }})
		}
		out = append(out, deed{"Uninstall", "Deletes its files.", "uninstall", false, func(l *cards.List) tea.Cmd { return s.uninstall(l, s.skill(name)) }})
	}
	return out
}

// Switches of a skill that is on for each app alone: this one first, then every other app the skills are turned off in alone
func (s *screen) apps(name string, skill *skillsv1.Skill) []deed {
	var out []deed
	for _, p := range s.places() {
		turn := func(*cards.List) tea.Cmd { return s.toggle(s.skill(name), p.app) }
		who := strings.TrimPrefix(p.where, "in ")
		d := deed{"Turn off " + p.where, "Only " + who + " stops offering it. The other apps keep it.", "disable", false, turn}
		if slices.Contains(skill.GetDisabledOn(), p.app) {
			d = deed{"Turn on " + p.where, strs.Capital(who) + " offers it again.", "enable", false, turn}
		}
		out = append(out, d)
	}
	return out
}

// A page of the skill as the agent loads it: what it is for, what it still needs, its tags, files and task, how it is written, and its
// SKILL.md
func (s *screen) readSkill(name string) tea.Cmd {
	s.hub.Busy("Reading " + name + "...")
	request := &skillsv1.ShowRequest{Scope: s.scope(), Name: name}
	return tui.Call(s.hub, func() (reading, error) { return s.fetch(request) }, func(read reading) tea.Cmd {
		s.hub.Quiet()
		return s.readPage(name, read)
	})
}

// A skill as the agent loads it, with the body of its SKILL.md under the front matter, which the page says in words above the body
type reading struct {
	response *skillsv1.ShowResponse
	body     string
}

// Reads a skill as the agent loads it and parses its SKILL.md, off the UI loop
func (s *screen) fetch(request *skillsv1.ShowRequest) (reading, error) {
	response, err := s.service.Show(s.kit.Env.Ctx, request)
	if err != nil {
		return reading{}, err
	}
	_, body := skills.Parse(response.GetContent())
	return reading{response: response, body: body}, nil
}

// The page of a skill as the agent loads it, its SKILL.md formatted under what the page says of it
func (s *screen) readPage(name string, read reading) tea.Cmd {
	return s.drawnPage("Read "+name, Screen+":read", func(w int, t theme.Theme) []string {
		return render.Blocks(readLines(read.response, w, t), render.Section("SKILL.md", s.markdown.Lines(read.body, w, t), t))
	})
}

// readLines returns the blocks above a skill's SKILL.md, wrapped to the width for a fitted page: what it is for and what it still needs,
// its tags, related skills and files as kit facts, its task, and how it is written.
func readLines(response *skillsv1.ShowResponse, w int, t theme.Theme) []string {
	about := []string{described(response.GetSkill().GetDescription())}
	if note := response.GetSetupNote(); note != "" {
		about = append(about, render.Warm(note, t))
	}
	// One that can't work here says so, which no setup changes
	if response.GetReadiness() == skills.Unsupported {
		about = append(about, render.Warm("This skill does not work on this computer, so the agent can't load it here.", t))
	}
	facts := render.Facts([]render.Fact{{Label: "Tags", Value: strings.Join(response.GetTags(), ", ")},
		{Label: "Related", Value: strings.Join(response.GetRelated(), ", ")}, {Label: "Files", Value: strings.Join(response.GetFiles(), ", ")}}, w, t)
	var lines []string
	if b := response.GetBlueprint(); b != nil {
		line := "Sets up a task that runs on the schedule " + b.GetSchedule()
		if b.GetDeliver() != "origin" {
			line += " and sends its result to " + b.GetDeliver()
		}
		if b.GetNoAgent() {
			line += ", without the agent"
		}
		lines = append(lines, render.Cool(line+".", t))
	}
	if problem := response.GetBlueprintError(); problem != "" {
		lines = append(lines, render.Bad("The task it sets up can't be read: "+problem, t))
	}
	var findings []string
	for _, f := range response.GetFindings() {
		// An error breaks the skill, a warning only weakens it
		paint := render.Warm
		if f.GetSeverity() == "error" {
			paint = render.Bad
		}
		findings = append(findings, paint(f.GetMessage(), t))
	}
	return render.Blocks(render.Item("", about, w), facts, render.Item("", lines, w), render.Section("How it is written", render.Item("", findings, w), t))
}

// Lets a built-in skill take updates again, or puts the copy icebath comes with back after the question, picked from the two on the skill's
// page l
func (s *screen) reset(l *cards.List, name string) tea.Cmd {
	choices := []tui.Choice{
		{ID: "follow", Title: "Resume updates", Detail: "Your copy stays until the next " + name + " update replaces it", Verb: "Reset"},
		{ID: "restore", Title: "Restore the original", Detail: "Deletes your copy, after a question", Verb: "Restore"},
	}
	run := func(restore bool) tea.Cmd {
		s.hub.Busy("Resetting " + name + "...")
		request := &skillsv1.ResetRequest{Scope: s.scope(), Name: name, Restore: restore}
		return tui.Call(s.hub, func() (*skillsv1.ResetResponse, error) {
			return s.service.Reset(s.kit.Env.Ctx, request)
		}, func(response *skillsv1.ResetResponse) tea.Cmd {
			return s.read(func() tea.Cmd { return s.copied(response.GetMessage(), response.GetSynced()) })
		})
	}
	return s.kit.PickFrom(s.hub, "Reset "+name, []string{"What to do with your copy of " + name + "."}, "reset", choices, "", func(choice tui.Choice) tea.Cmd {
		if choice.ID != "restore" {
			return run(false)
		}
		l.Confirm(cards.Question{Text: "Put back the copy of " + name + " icebath comes with? Your copy and the changes in it are deleted.",
			Verb: "Restore", Deletes: true}, func() tea.Cmd { return run(true) })
		return nil
	})
}

// Uninstalls a skill the hub installed, after the question
func (s *screen) uninstall(l *cards.List, skill *skillsv1.Skill) tea.Cmd {
	if skill == nil {
		return nil
	}
	l.Confirm(cards.Question{Text: "Uninstall " + skill.GetName() + "? Its files are deleted, and the agent is no longer offered it.", Verb: "Uninstall",
		Deletes: true}, func() tea.Cmd {
		s.hub.Busy("Uninstalling " + skill.GetName() + "...")
		request := &skillsv1.UninstallRequest{Scope: s.scope(), Name: skill.GetName()}
		return tui.Call(s.hub, func() (*skillsv1.UninstallResponse, error) {
			return s.service.Uninstall(s.kit.Env.Ctx, request)
		}, func(response *skillsv1.UninstallResponse) tea.Cmd {
			if !response.GetOk() {
				return s.hub.Fail(response.GetMessage())
			}
			// The page of a skill that is gone goes with it. A list it was uninstalled from stays, and says it is done once it no longer
			// shows the skill
			var back tea.Cmd
			if strings.HasPrefix(l.Key(), Screen+":skill:") && s.hub.Holds(l) {
				back = s.hub.Close(l)
			}
			return tea.Batch(back, s.read(func() tea.Cmd { return s.hub.Done(response.GetMessage()) }))
		})
	})
	return nil
}
