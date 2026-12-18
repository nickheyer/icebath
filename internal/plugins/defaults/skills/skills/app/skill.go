package app

import (
	"fmt"
	"slices"
	"strings"
	"sync"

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

// categoryPage opens a category subpage with per-skill toggles and bulk category actions.
func (s *screen) categoryPage(name string) tea.Cmd {
	t := s.kit.Env.Theme
	title := plain(name)
	if category := s.category(name); category != nil {
		title = plain(category.GetTitle())
	}
	var shown []*skillsv1.Skill
	var every []*act
	// Cached row cells stamped with load generation and theme ID.
	var made cached
	var view *cards.List
	view = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   title,
		Glyph:   t.Glyphs.Ext,
		Key:     Screen + ":category:" + name,
		Context: context,
		Shared:  []string{cards.HubContext},
		Primary: "hub.use",
		// Show enabled counts in the footer without shifting list rows.
		Status: func() string {
			if category := s.category(name); category != nil {
				return categoryStatus(category)
			}
			return ""
		},
		Columns: configapp.Columns,
		Rows: func() [][]string {
			cur := s.kit.Env.Theme
			if look := cur.ID(); !made.ok || made.gen != s.gen || made.look != look {
				shown = s.skillsOf(name)
				every = s.turnEvery(shown)
				cells := make([][]string, len(shown), len(shown)+len(every))
				for i, skill := range shown {
					cells[i] = []string{plain(skill.GetName()), "", skillState(skill.GetShown(), cur)}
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

// categoryStatus formats the enabled/total summary for a category footer.
func categoryStatus(category *skillsv1.Category) string {
	switch on, total := category.GetOn(), category.GetTotal(); {
	case total == 1 && on == 1:
		return "1 skill on"
	case total == 1:
		return "1 skill off"
	case on == total:
		return fmt.Sprintf("All %d skills on", total)
	case on == 0:
		return fmt.Sprintf("All %d skills off", total)
	default:
		return fmt.Sprintf("%d of %d skills on", on, total)
	}
}

// Returns footer hints for a skill row.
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

// Toggles a skill locally if disabled only on this surface, or globally otherwise.
func (s *screen) turn(skill *skillsv1.Skill) tea.Cmd {
	switch {
	case skill.GetEssential():
		return s.hub.Fail(skill.GetName() + " is essential and cannot be disabled.")
	case skill.GetEnabled() && slices.Contains(skill.GetDisabledOn(), surface):
		return s.toggle(skill, surface)
	}
	return s.toggle(skill, "")
}

// Toggles a single skill globally or for a specific app surface.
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

// Calls Toggle for names globally or on a specific surface and displays the result.
func (s *screen) switchSkills(names []string, on bool, where string) tea.Cmd {
	s.hub.Busy("Saving...")
	request := &skillsv1.ToggleRequest{Scope: s.scope(), Names: names, Enabled: on, Surface: where}
	return tui.Call(s.hub, func() (*skillsv1.ToggleResponse, error) {
		return s.service.Toggle(s.kit.Env.Ctx, request)
	}, func(response *skillsv1.ToggleResponse) tea.Cmd {
		// Keep the busy indicator active until reloaded rows reflect the change.
		return tea.Batch(s.read(func() tea.Cmd { return s.hub.Done(response.GetSaid()) }), s.options.Load(nil))
	})
}

// Builds global and per-app bulk toggle actions for a category's non-essential skills.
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
	out := []*act{{title: "Disable all", about: "Disables all non-essential skills in this category across every app.", verb: "disable",
		run: func(*cards.List) tea.Cmd { return s.switchSkills(names, false, "") }}}
	if len(enabled) < len(names) {
		out[0] = &act{title: "Enable all", about: "Enables all skills in this category across every app.", verb: "enable",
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
		a := &act{title: "Turn all off " + p.where, about: "Disables these skills only in " + who + ".", verb: "disable",
			run: func(*cards.List) tea.Cmd { return s.switchSkills(enabled, false, p.app) }}
		if !on {
			a = &act{title: "Turn all on " + p.where, about: "Re-enables these skills in " + who + ".", verb: "enable",
				run: func(*cards.List) tea.Cmd { return s.switchSkills(enabled, true, p.app) }}
		}
		out = append(out, a)
	}
	return out
}

// Target app surface identifier and display suffix.
type place struct{ app, where string }

// Returns available app surfaces with the current app ordered first.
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

// Row model for a skill detail action.
type deed struct {
	title, about, verb string
	opens              bool
	run                func(l *cards.List) tea.Cmd
}

// skillPage opens a skill's detail view showing status, origin, toggles, preview, and source actions.
func (s *screen) skillPage(name string) tea.Cmd {
	t := s.kit.Env.Theme
	var shown []deed
	// Cached row cells stamped with load generation and theme ID.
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
			cur := s.kit.Env.Theme
			if look := cur.ID(); !made.ok || made.gen != s.gen || made.look != look {
				shown = s.deeds(name)
				if skill := s.skill(name); skill != nil {
					// The About row is non-interactive and displays state and metadata in the detail pane.
					shown = append([]deed{{title: "About", about: plain(skill.GetShown())}}, shown...)
				}
				cells := make([][]string, len(shown))
				for i, d := range shown {
					mark := ""
					if d.opens {
						mark = render.Dim(cur.Glyphs.Forward, cur)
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

// Formats a skill's availability summary followed by origin and metadata facts.
func (s *screen) skillState(skill *skillsv1.Skill) []string {
	var said string
	switch skill.GetShown() {
	case "Always on":
		said = "Always enabled (referenced by agent instructions)."
	case "Off":
		said = "Disabled in all apps."
	case "Off in this app":
		said = "Disabled in this app; enabled in other apps."
	default:
		said = "On."
		if away := s.offIn(skill); away != "" {
			said = "Enabled here; disabled in " + away + "."
		}
	}
	return append([]string{said}, s.facts(skill)...)
}

// Returns a formatted list of other apps where this skill is disabled.
func (s *screen) offIn(skill *skillsv1.Skill) string {
	var titles []string
	for _, known := range s.state.GetSurfaces() {
		if known.GetName() != surface && slices.Contains(skill.GetDisabledOn(), known.GetName()) {
			titles = append(titles, strings.ToLower(plain(known.GetTitle())))
		}
	}
	return strs.And(titles)
}

// Display labels for hub trust levels, built on first use.
var trustWords = sync.OnceValue(func() map[string]string {
	return map[string]string{"builtin": "Official", "trusted": "Trusted", "community": "Community"}
})

// Formats a sentence describing a skill's origin.
func origin(skill *skillsv1.Skill) string {
	switch skill.GetSource() {
	case "builtin":
		if skill.GetModified() {
			return "Built-in skill (modified locally; skipped by updates)."
		}
		return "Built-in skill."
	case "hub":
		if trust := trustWords()[skill.GetTrust()]; trust != "" {
			return "Installed from the skill hub. " + trust + "."
		}
		return "Installed from the skill hub."
	case "local":
		return "Local personal skill."
	case "project":
		return "Project skill."
	case "create_dir":
		return "Created in your new-skills directory."
	case "external":
		return "Loaded from an external skills directory."
	case "plugin":
		return "Provided by a plugin."
	}
	return "Source: " + plain(skill.GetSource()) + "."
}

// Builds detail lines for origin, slash command, usage, locks, and Python environments.
func (s *screen) facts(skill *skillsv1.Skill) []string {
	t := s.kit.Env.Theme
	lines := []string{render.Dim(origin(skill), t)}
	if command := plain(skill.GetCommand()); command != "" {
		lines = append(lines, render.Dim("Slash command: /"+command+".", t))
	} else if note := drawable(skill.GetCommandNote()); note != "" {
		lines = append(lines, render.Warm(note+".", t))
	}
	if usage := used(skill); usage != "" {
		lines = append(lines, render.Dim(usage, t))
	}
	if skill.GetPinned() {
		lines = append(lines, render.Dim("Pinned (exempt from unused archiving).", t))
	}
	if skill.GetLocked() {
		lines = append(lines, render.Dim("Locked (protected from agent edits).", t))
	}
	switch skill.GetState() {
	case "stale":
		lines = append(lines, render.Warm("Unused for an extended period.", t))
	case "archived":
		lines = append(lines, render.Warm("Archived due to inactivity.", t))
	}
	lines = append(lines, s.python(skill)...)
	return append(lines, render.Dim("Path: "+plain(skill.GetPath())+".", t))
}

// Formats non-zero usage, read, and edit counts with last-activity date.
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

// Joins sanitized Python environment titles into a list.
func setTitles(sets []*skillsv1.PythonSet) string {
	titles := make([]string, len(sets))
	for i, set := range sets {
		titles[i] = plain(set.GetTitle())
	}
	return strs.And(titles)
}

// Formats availability lines for each Python environment required by a skill.
func (s *screen) python(skill *skillsv1.Skill) []string {
	t := s.kit.Env.Theme
	sets := skill.GetPythonSets()
	if remote := s.state.GetRemote(); remote != "" && len(sets) > 0 {
		it := "it"
		if len(sets) > 1 {
			it = "them"
		}
		return []string{render.Dim("Scripts require "+setTitles(sets)+". Because commands run on "+plain(remote)+", install "+it+" remotely per the skill's instructions.", t)}
	}
	var lines []string
	for _, set := range sets {
		title := plain(set.GetTitle())
		switch {
		case set.GetUnsupported() != "":
			lines = append(lines, render.Warm("Scripts require "+title+" (unsupported here: "+strs.Full(drawable(set.GetUnsupported()))+")", t))
		case set.GetInstalled():
			lines = append(lines, render.Dim("Scripts require "+title+" (installed).", t))
		default:
			lines = append(lines, render.Warm("Scripts require "+title+" (not installed).", t))
		}
	}
	return lines
}

// Returns missing, installable local Python environments for skill.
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

// Installs missing Python environments via the package service on a background job page.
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

// Actions available for a skill in its current state.
func (s *screen) deeds(name string) []deed {
	skill := s.skill(name)
	if skill == nil {
		return nil
	}
	var out []deed
	if !skill.GetEssential() {
		turn := deed{"Disable", "Disables this skill across all apps.", "disable", false, func(*cards.List) tea.Cmd { return s.toggle(s.skill(name), "") }}
		if !skill.GetEnabled() {
			turn = deed{"Enable", "Enables this skill across all apps.", "enable", false, func(*cards.List) tea.Cmd { return s.toggle(s.skill(name), "") }}
		}
		out = append(out, turn)
	}
	out = append(out, deed{"Read", "Displays skill instructions, metadata, and files.", "read", true, func(*cards.List) tea.Cmd { return s.readSkill(name) }})
	if missing := s.missingPython(skill); len(missing) > 0 {
		out = append(out, deed{"Install " + setTitles(missing), "Installs required Python packages locally.", "install", false,
			func(*cards.List) tea.Cmd { return s.installPython(missing) }})
	}
	if skill.GetEnabled() && !skill.GetEssential() {
		out = append(out, s.apps(name, skill)...)
	}
	switch skill.GetSource() {
	case "builtin":
		if skill.GetModified() {
			out = append(out, deed{"Compare", "Shows differences from the bundled version.", "open", true,
				func(*cards.List) tea.Cmd { return s.diff(name) }})
		}
		out = append(out, deed{"Reset", "Resumes updates or restores the bundled version.", "reset", true,
			func(l *cards.List) tea.Cmd { return s.reset(l, name) }})
	case "local", "create_dir":
		out = append(out, deed{"Publish", "Publishes this skill to GitHub or ClawHub.", "publish", true,
			func(*cards.List) tea.Cmd { return s.publish(s.skill(name)) }})
	case "hub":
		out = append(out, deed{"Update", "Updates to the latest version unless locally modified.", "update", false,
			func(*cards.List) tea.Cmd { return s.update(name, false, s.reload) }},
			deed{"Update over your changes", "Updates to the latest version, overwriting local edits.", "update", false,
				func(*cards.List) tea.Cmd { return s.update(name, true, s.reload) }},
			deed{"Scan", "Re-runs security and deep Python scans.", "scan", false, func(*cards.List) tea.Cmd { return s.audit(name) }})
		if skill.GetTrust() == "builtin" {
			out = append(out, deed{"Restore", "Restores the official copy and backs up yours.", "restore", false,
				func(*cards.List) tea.Cmd { return s.repair(name, true) }})
		}
		out = append(out, deed{"Uninstall", "Deletes this skill's files.", "uninstall", false, func(l *cards.List) tea.Cmd { return s.uninstall(l, s.skill(name)) }})
	}
	return out
}

// Builds per-app enable/disable actions for an enabled non-essential skill.
func (s *screen) apps(name string, skill *skillsv1.Skill) []deed {
	var out []deed
	for _, p := range s.places() {
		turn := func(*cards.List) tea.Cmd { return s.toggle(s.skill(name), p.app) }
		who := strings.TrimPrefix(p.where, "in ")
		d := deed{"Turn off " + p.where, "Disables this skill only in " + who + ".", "disable", false, turn}
		if slices.Contains(skill.GetDisabledOn(), p.app) {
			d = deed{"Turn on " + p.where, "Re-enables this skill in " + who + ".", "enable", false, turn}
		}
		out = append(out, d)
	}
	return out
}

// Fetches skill details as loaded by the agent and opens the read view.
func (s *screen) readSkill(name string) tea.Cmd {
	s.hub.Busy("Reading " + plain(name) + "...")
	request := &skillsv1.ShowRequest{Scope: s.scope(), Name: name}
	return tui.Call(s.hub, func() (reading, error) { return s.fetch(request) }, func(read reading) tea.Cmd {
		s.hub.Quiet()
		return s.readPage(name, read)
	})
}

// Stores the ShowResponse and parsed SKILL.md body.
type reading struct {
	response *skillsv1.ShowResponse
	body     string
}

// Fetches skill metadata and parses its SKILL.md body.
func (s *screen) fetch(request *skillsv1.ShowRequest) (reading, error) {
	response, err := s.service.Show(s.kit.Env.Ctx, request)
	if err != nil {
		return reading{}, err
	}
	_, body := skills.Parse(response.GetContent())
	return reading{response: response, body: body}, nil
}

// Pushes a fitted page displaying skill metadata and formatted SKILL.md.
func (s *screen) readPage(name string, read reading) tea.Cmd {
	return s.drawnPage("Read "+name, Screen+":read", func(w int, t theme.Theme) []string { return s.readBody(read, w, t) })
}

// readBody formats metadata blocks and sanitized SKILL.md markdown.
func (s *screen) readBody(read reading, w int, t theme.Theme) []string {
	return render.Blocks(readLines(read.response, w, t), render.Section("SKILL.md", s.markdown.Lines(drawable(read.body), w, t), t))
}

// readLines formats sanitized metadata, warnings, blueprint info, and lint findings above SKILL.md.
func readLines(response *skillsv1.ShowResponse, w int, t theme.Theme) []string {
	about := []string{described(response.GetSkill().GetDescription())}
	if note := drawable(response.GetSetupNote()); note != "" {
		about = append(about, render.Warm(note, t))
	}
	// Warn when a skill is unsupported on the current platform.
	if response.GetReadiness() == skills.Unsupported {
		about = append(about, render.Warm("This skill is not supported on this platform and cannot load here.", t))
	}
	facts := render.Facts([]render.Fact{{Label: "Tags", Value: strings.Join(plainAll(response.GetTags()), ", ")},
		{Label: "Related", Value: strings.Join(plainAll(response.GetRelated()), ", ")},
		{Label: "Files", Value: strings.Join(plainAll(response.GetFiles()), ", ")}}, w, t)
	var lines []string
	if b := response.GetBlueprint(); b != nil {
		line := "Configures a scheduled task on " + plain(b.GetSchedule())
		if b.GetDeliver() != "origin" {
			line += " delivering output to " + plain(b.GetDeliver())
		}
		if b.GetNoAgent() {
			line += " without invoking the agent"
		}
		lines = append(lines, render.Cool(line+".", t))
	}
	if problem := response.GetBlueprintError(); problem != "" {
		lines = append(lines, render.Bad("Invalid blueprint configuration: "+drawable(problem), t))
	}
	var findings []string
	for _, f := range response.GetFindings() {
		// Errors prevent loading; warnings reduce quality.
		paint := render.Warm
		if f.GetSeverity() == "error" {
			paint = render.Bad
		}
		findings = append(findings, paint(drawable(f.GetMessage()), t))
	}
	return render.Blocks(render.Item("", about, w), facts, render.Item("", lines, w), render.Section("How it is written", render.Item("", findings, w), t))
}

// Prompts to resume updates for a modified built-in skill or restore its original files.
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
	return s.kit.PickFrom(s.hub, "Reset "+plain(name), []string{"Choose how to reset " + plain(name) + "."}, "reset", resetChoices(name), "",
		func(choice tui.Choice) tea.Cmd {
			if choice.ID != "restore" {
				return run(false)
			}
			l.Confirm(restoringCopy(name), func() tea.Cmd { return run(true) })
			return nil
		})
}

// resetChoices returns reset options for a modified built-in skill.
func resetChoices(name string) []tui.Choice {
	return []tui.Choice{
		{ID: "follow", Title: "Resume updates", Detail: "Keeps your copy until the next " + plain(name) + " update replaces it", Verb: "Reset"},
		{ID: "restore", Title: "Restore the original", Detail: "Deletes your edits after confirmation", Verb: "Restore"},
	}
}

// restoringCopy builds the confirmation prompt before overwriting a modified built-in skill.
func restoringCopy(name string) cards.Question {
	return cards.Question{Text: "Restore the bundled copy of " + plain(name) + "? Your local edits will be deleted.",
		Verb: "Restore", Deletes: true}
}

// uninstalling builds the confirmation prompt before uninstalling a hub skill.
func uninstalling(skill *skillsv1.Skill) cards.Question {
	return cards.Question{Text: "Uninstall " + plain(skill.GetName()) + "? Its files will be deleted.",
		Verb: "Uninstall", Deletes: true}
}

// Prompts to uninstall a hub skill and closes its detail page if open.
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
			// Close single-skill detail pages after uninstall; keep parent lists open.
			var back tea.Cmd
			if strings.HasPrefix(l.Key(), Screen+":skill:") && s.hub.Holds(l) {
				back = s.hub.Close(l)
			}
			return tea.Batch(back, s.read(func() tea.Cmd { return s.hub.Done(response.GetMessage()) }))
		})
	})
	return nil
}
