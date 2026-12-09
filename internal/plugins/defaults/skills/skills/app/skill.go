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

// Opens a category page over the area page: a count of its skills that are on in the trailer, then one switch per skill, enter opening
// the skill's page and t turning it on or off, then switches for the whole category, in every app and in each single app
func (s *screen) categoryPage(name string) tea.Cmd {
	t := s.kit.Env.Theme
	title := plain(name)
	if category := s.category(name); category != nil {
		title = plain(category.GetTitle())
	}
	var shown []*skillsv1.Skill
	var every []*act
	// Cells as last made, with the reading generation and the theme they were made for. The same cells are returned until either changes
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
					cells[i] = []string{plain(skill.GetName()), "", skillState(skill.GetShown(), t)}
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

// Buttons for a skill row: open, then its switch or the reason it stays on, then uninstall for a hub skill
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

// Flips a skill row's switch to match the state the row shows: a skill that is off only in this app comes back on here, and any other
// skill goes on or off in every app
func (s *screen) turn(skill *skillsv1.Skill) tea.Cmd {
	switch {
	case skill.GetEssential():
		return s.hub.Fail(skill.GetName() + " stays enabled, because the agent's instructions mention it.")
	case skill.GetEnabled() && slices.Contains(skill.GetDisabledOn(), surface):
		return s.toggle(skill, surface)
	}
	return s.toggle(skill, "")
}

// Turns a skill on or off for every app or for one app only, through the shared switch call, and shows the note the service returns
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

// Turns the named skills on or off, in every app or only in the named app, and shows what the service says it did
func (s *screen) switchSkills(names []string, on bool, where string) tea.Cmd {
	s.hub.Busy("Saving...")
	request := &skillsv1.ToggleRequest{Scope: s.scope(), Names: names, Enabled: on, Surface: where}
	return tui.Call(s.hub, func() (*skillsv1.ToggleResponse, error) {
		return s.service.Toggle(s.kit.Env.Ctx, request)
	}, func(response *skillsv1.ToggleResponse) tea.Cmd {
		// The busy note stays until the rows show what the change did
		return tea.Batch(s.read(func() tea.Cmd { return s.hub.Done(response.GetSaid()) }), s.options.Load(nil))
	})
}

// Switches for every skill in a category. The first works in every app: it turns them off while every skill that can be turned off is on,
// and on otherwise. Then one per app, this app first, for the skills turned on in every app: it turns them off there while all of them are
// on there, and on otherwise. There are no switches when no skill can be turned off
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

// An app with its own skill switches, and the words that place something in it
type place struct{ app, where string }

// The apps with their own skill switches, each with the words that place something in it: this app first, then the others
func (s *screen) places() []place {
	var out []place
	for _, known := range s.state.GetSurfaces() {
		if known.GetName() == surface {
			out = append([]place{{app: surface, where: "in this app"}}, out...)
			continue
		}
		out = append(out, place{app: known.GetName(), where: "in the " + strings.ToLower(plain(known.GetTitle()))})
	}
	return out
}

// Skill page row: something done to the skill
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
	// Cells as last made, with the reading generation and the theme they were made for. The same cells are returned until either changes
	var made cached
	var view *cards.List
	view = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   plain(name),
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
					shown = append([]deed{{title: "About", about: plain(skill.GetShown())}}, shown...)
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
		Empty: func() string { return "Skill not found: " + plain(name) },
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
			titles = append(titles, strings.ToLower(plain(known.GetTitle())))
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
	return "From " + plain(skill.GetSource()) + "."
}

// Skill facts under its state: where it comes from, its slash command, how it was used, what holds it, and its file
func (s *screen) facts(skill *skillsv1.Skill) []string {
	t := s.kit.Env.Theme
	lines := []string{render.Dim(origin(skill), t)}
	if command := plain(skill.GetCommand()); command != "" {
		lines = append(lines, render.Dim("Its slash command is /"+command+".", t))
	} else if note := drawable(skill.GetCommandNote()); note != "" {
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
	return append(lines, render.Dim("Its file is "+plain(skill.GetPath())+".", t))
}

// How often a skill was used, read and changed, leaving out zero counts, and when last. Empty when the skill was never used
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
		if when := strs.On(last.AsTime()); when != "" {
			said += " Last " + when + "."
		}
	}
	return said
}

// Python set titles, joined into a list for the user, safe to draw
func setTitles(sets []*skillsv1.PythonSet) string {
	titles := make([]string, len(sets))
	for i, set := range sets {
		titles[i] = plain(set.GetTitle())
	}
	return strs.And(titles)
}

// The state of each Python set a skill's scripts need, one line per set: installed, missing, or unable to be installed here. While commands
// run elsewhere, a single line says to set them up there
func (s *screen) python(skill *skillsv1.Skill) []string {
	t := s.kit.Env.Theme
	sets := skill.GetPythonSets()
	if remote := s.state.GetRemote(); remote != "" && len(sets) > 0 {
		it := "it"
		if len(sets) > 1 {
			it = "them"
		}
		return []string{render.Dim("Its scripts need "+setTitles(sets)+". Commands run on "+plain(remote)+", so set "+it+" up there following the skill's instructions.", t)}
	}
	var lines []string
	for _, set := range sets {
		title := plain(set.GetTitle())
		switch {
		case set.GetUnsupported() != "":
			lines = append(lines, render.Warm("Its scripts need "+title+", which can't be installed on this computer: "+strs.Full(drawable(set.GetUnsupported())), t))
		case set.GetInstalled():
			lines = append(lines, render.Dim("Its scripts need "+title+", which is installed.", t))
		default:
			lines = append(lines, render.Warm("Its scripts need "+title+", which is not installed.", t))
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

// Installs the Python sets a skill's scripts need on the computer that runs the server, the same way Programs installs them, on a job page
// that keeps running to its end when the page is closed. The skills are read again once it ends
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

// Actions available for a skill in its current state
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

// Per-app switches for a skill that is on: this app first, then every other app with its own skill switches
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

// Reads the skill the way the agent loads it and opens a page showing what it is for, what it still needs, its tags, files and task, how it
// is written, and its SKILL.md
func (s *screen) readSkill(name string) tea.Cmd {
	s.hub.Busy("Reading " + plain(name) + "...")
	request := &skillsv1.ShowRequest{Scope: s.scope(), Name: name}
	return tui.Call(s.hub, func() (reading, error) { return s.fetch(request) }, func(read reading) tea.Cmd {
		s.hub.Quiet()
		return s.readPage(name, read)
	})
}

// A skill the way the agent loads it, with its SKILL.md body after the front matter. The page puts the front matter into words above the
// body
type reading struct {
	response *skillsv1.ShowResponse
	body     string
}

// Reads a skill the way the agent loads it and parses its SKILL.md, off the UI loop
func (s *screen) fetch(request *skillsv1.ShowRequest) (reading, error) {
	response, err := s.service.Show(s.kit.Env.Ctx, request)
	if err != nil {
		return reading{}, err
	}
	_, body := skills.Parse(response.GetContent())
	return reading{response: response, body: body}, nil
}

// Page showing a skill the way the agent loads it, with its formatted SKILL.md under the page's notes about it
func (s *screen) readPage(name string, read reading) tea.Cmd {
	return s.drawnPage("Read "+name, Screen+":read", func(w int, t theme.Theme) []string { return s.readBody(read, w, t) })
}

// readBody returns the lines of a skill's read page at the width: the notes about the skill, then its SKILL.md formatted. The skill's
// author wrote the SKILL.md, so it is made safe to draw before it is read as markdown
func (s *screen) readBody(read reading, w int, t theme.Theme) []string {
	return render.Blocks(readLines(read.response, w, t), render.Section("SKILL.md", s.markdown.Lines(drawable(read.body), w, t), t))
}

// readLines returns the blocks above a skill's SKILL.md, wrapped to the width for a fitted page: what it is for and what it still needs,
// its tags, related skills and files as kit facts, its task, and how it is written. Every word from the skill reads safe to draw.
func readLines(response *skillsv1.ShowResponse, w int, t theme.Theme) []string {
	about := []string{described(response.GetSkill().GetDescription())}
	if note := drawable(response.GetSetupNote()); note != "" {
		about = append(about, render.Warm(note, t))
	}
	// A skill that can't work on this computer gets a warning, because no setup fixes that
	if response.GetReadiness() == skills.Unsupported {
		about = append(about, render.Warm("This skill does not work on this computer, so the agent can't load it here.", t))
	}
	facts := render.Facts([]render.Fact{{Label: "Tags", Value: strings.Join(plainAll(response.GetTags()), ", ")},
		{Label: "Related", Value: strings.Join(plainAll(response.GetRelated()), ", ")},
		{Label: "Files", Value: strings.Join(plainAll(response.GetFiles()), ", ")}}, w, t)
	var lines []string
	if b := response.GetBlueprint(); b != nil {
		line := "Sets up a task that runs on the schedule " + plain(b.GetSchedule())
		if b.GetDeliver() != "origin" {
			line += " and sends its result to " + plain(b.GetDeliver())
		}
		if b.GetNoAgent() {
			line += ", without the agent"
		}
		lines = append(lines, render.Cool(line+".", t))
	}
	if problem := response.GetBlueprintError(); problem != "" {
		lines = append(lines, render.Bad("The task it sets up can't be read: "+drawable(problem), t))
	}
	var findings []string
	for _, f := range response.GetFindings() {
		// An error breaks the skill, a warning only weakens it
		paint := render.Warm
		if f.GetSeverity() == "error" {
			paint = render.Bad
		}
		findings = append(findings, paint(drawable(f.GetMessage()), t))
	}
	return render.Blocks(render.Item("", about, w), facts, render.Item("", lines, w), render.Section("How it is written", render.Item("", findings, w), t))
}

// Lets a built-in skill take updates again, or puts the copy icebath comes with back after the question, picked from the two on the skill's
// page l
func (s *screen) reset(l *cards.List, name string) tea.Cmd {
	run := func(restore bool) tea.Cmd {
		s.hub.Busy("Resetting " + plain(name) + "...")
		request := &skillsv1.ResetRequest{Scope: s.scope(), Name: name, Restore: restore}
		return tui.Call(s.hub, func() (*skillsv1.ResetResponse, error) {
			return s.service.Reset(s.kit.Env.Ctx, request)
		}, func(response *skillsv1.ResetResponse) tea.Cmd {
			return s.read(func() tea.Cmd { return s.copied(response.GetMessage(), response.GetSynced()) })
		})
	}
	return s.kit.PickFrom(s.hub, "Reset "+plain(name), []string{"What to do with your copy of " + plain(name) + "."}, "reset", resetChoices(name), "",
		func(choice tui.Choice) tea.Cmd {
			if choice.ID != "restore" {
				return run(false)
			}
			l.Confirm(restoringCopy(name), func() tea.Cmd { return run(true) })
			return nil
		})
}

// resetChoices returns the two ways to reset the built-in skill with the name: taking updates again, or putting back the original
func resetChoices(name string) []tui.Choice {
	return []tui.Choice{
		{ID: "follow", Title: "Resume updates", Detail: "Your copy stays until the next " + plain(name) + " update replaces it", Verb: "Reset"},
		{ID: "restore", Title: "Restore the original", Detail: "Deletes your copy, after a question", Verb: "Restore"},
	}
}

// restoringCopy is the question asked before the copy of the built-in skill with the name that icebath comes with goes back in place
func restoringCopy(name string) cards.Question {
	return cards.Question{Text: "Put back the copy of " + plain(name) + " icebath comes with? Your copy and the changes in it are deleted.",
		Verb: "Restore", Deletes: true}
}

// uninstalling is the question asked before a skill the hub installed is uninstalled
func uninstalling(skill *skillsv1.Skill) cards.Question {
	return cards.Question{Text: "Uninstall " + plain(skill.GetName()) + "? Its files are deleted, and the agent is no longer offered it.",
		Verb: "Uninstall", Deletes: true}
}

// Uninstalls a skill the hub installed, after the question
func (s *screen) uninstall(l *cards.List, skill *skillsv1.Skill) tea.Cmd {
	if skill == nil {
		return nil
	}
	l.Confirm(uninstalling(skill), func() tea.Cmd {
		s.hub.Busy("Uninstalling " + plain(skill.GetName()) + "...")
		request := &skillsv1.UninstallRequest{Scope: s.scope(), Name: skill.GetName()}
		return tui.Call(s.hub, func() (*skillsv1.UninstallResponse, error) {
			return s.service.Uninstall(s.kit.Env.Ctx, request)
		}, func(response *skillsv1.UninstallResponse) tea.Cmd {
			if !response.GetOk() {
				return s.hub.Fail(response.GetMessage())
			}
			// A skill page closes when its skill is uninstalled. Any other list stays open, and the done note appears once the list no
			// longer shows the skill
			var back tea.Cmd
			if strings.HasPrefix(l.Key(), Screen+":skill:") && s.hub.Holds(l) {
				back = s.hub.Close(l)
			}
			return tea.Batch(back, s.read(func() tea.Cmd { return s.hub.Done(response.GetMessage()) }))
		})
	})
	return nil
}
