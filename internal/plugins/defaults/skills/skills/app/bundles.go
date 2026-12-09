package app

import (
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/skills"
	skillsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Bundle with the given name as last read, nil when there is none
func (s *screen) bundle(name string) *skillsv1.Bundle {
	for _, b := range s.bundled {
		if b.GetName() == name {
			return b
		}
	}
	return nil
}

// Opens the bundles: each by its slash command with the count of skills it loads, enter opening its page, and the row that adds one
func (s *screen) bundles() tea.Cmd {
	t := s.kit.Env.Theme
	var list *cards.List
	list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   "Bundles",
		Glyph:   t.Glyphs.Ext,
		Key:     Screen + ":bundles",
		Context: cards.HubContext,
		Primary: "hub.use",
		// The frame's trailer shows the bundles' folder.
		Status: func() string {
			if s.bundleDir == "" {
				return ""
			}
			return "Kept in " + plain(s.bundleDir)
		},
		Columns: configapp.Columns,
		Rows: func() [][]string {
			rows := make([][]string, 0, len(s.bundled)+1)
			for _, b := range s.bundled {
				rows = append(rows, bundleRow(b))
			}
			return append(rows, []string{"Add a bundle", render.Dim(t.Glyphs.Forward, t), ""})
		},
		Detail: func(i int) []string {
			if i >= len(s.bundled) {
				return []string{"A slash command that loads the skills you tick."}
			}
			return bundleLines(s.bundled[i])
		},
		Free: map[string]bool{"hub.add": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch {
			case i < 0:
				return []wm.Hint{{Action: "hub.add", Label: "add"}}
			case i >= len(s.bundled):
				return []wm.Hint{{Action: "hub.use", Label: "add"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "hub.remove", Label: "remove"}, {Action: "hub.add", Label: "add"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				if i >= len(s.bundled) {
					return s.addBundle(l)
				}
				return s.bundlePage(s.bundled[i].GetName())
			},
			"hub.add": func(l *cards.List, _ int) tea.Cmd { return s.addBundle(l) },
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i >= len(s.bundled) {
					return nil
				}
				return s.removeBundle(l, s.bundled[i])
			},
		},
	})
	s.views.Add(list)
	list.ToggleDetail()
	return s.hub.Push(list)
}

// bundleRow returns a bundle's row: its slash command and how many skills it loads, safe to draw
func bundleRow(b *skillsv1.Bundle) []string {
	return []string{"/" + plain(b.GetSlug()), "", strs.Count(len(b.GetSkills()), "skill")}
}

// bundleLines returns the lines under the bundles about a bundle: the skills it loads and its description, safe to draw
func bundleLines(b *skillsv1.Bundle) []string {
	lines := []string{"Loads " + strs.And(plainAll(b.GetSkills())) + "."}
	if b.GetDescription() != "" {
		lines = append(lines, described(b.GetDescription()))
	}
	return lines
}

// kept returns the text a typed field of a stored text sends: the stored text, trimmed, when the field holds what it opened with, safe to
// draw, and the typed text otherwise, so a field the user left as it opened changes nothing
func kept(typed, shown, stored string) string {
	if typed == strings.TrimSpace(shown) {
		return strings.TrimSpace(stored)
	}
	return typed
}

// Adds a bundle in two steps: its name, then the skills it loads, ticked from your skills under their categories. Nothing is kept until the
// last step succeeds. The note then says what was made and the list selects the new bundle
func (s *screen) addBundle(list *cards.List) tea.Cmd {
	f := s.kit.Flow(s.hub, "Add a bundle")
	name := cards.Field{ID: "name", Label: "Name", Check: func(typed string) string { return s.bundleName(typed, nil) },
		Help: "Its slash command is the name in lower case with dashes."}
	ticked := map[string]bool{}
	return f.Ask("", []cards.Field{name}, "Next", func(values map[string]string) tea.Cmd {
		named := strings.TrimSpace(values["name"])
		return f.Show(s.skillTicks("Add a bundle", "The skills /"+slug(named)+" loads.", "Add /"+slug(named), ticked, func(names []string) tea.Cmd {
			if len(names) == 0 {
				return s.hub.Fail("Tick at least one skill for the bundle to load.")
			}
			return s.saveBundle(&skillsv1.SaveBundleRequest{Name: named, Skills: names}, "Added /"+slug(named)+".", func() tea.Cmd { return f.End() },
				func() {
					list.Select(slices.IndexFunc(s.bundled, func(b *skillsv1.Bundle) bool { return b.GetName() == named }))
				})
		}))
	})
}

// Problem with a name typed for a bundle, empty when the name can be kept: an empty name, a name that yields an empty slash command, or
// a name another bundle already uses for its slash command, unless that bundle is the one being renamed
func (s *screen) bundleName(typed string, renamed *skillsv1.Bundle) string {
	typed = strings.TrimSpace(typed)
	switch {
	case typed == "":
		return "Give the bundle a name."
	case slug(typed) == "":
		return "A name needs a letter or a digit, since its slash command is made of them."
	}
	for _, b := range s.bundled {
		if b.GetSlug() == slug(typed) && (renamed == nil || b.GetName() != renamed.GetName()) {
			return "The bundle " + plain(b.GetName()) + " has the slash command /" + plain(b.GetSlug()) + " already."
		}
	}
	return ""
}

// Slash command for a bundle name, made by the same rule as skill slash commands
func slug(name string) string {
	return skills.Slug(strings.TrimSpace(name))
}

// Saves a bundle whole, then runs then and says what was done once the bundles are read again and show it. The after callback then selects
// what was made
func (s *screen) saveBundle(request *skillsv1.SaveBundleRequest, told string, then func() tea.Cmd, after func()) tea.Cmd {
	request.Scope = s.scope()
	s.hub.Busy("Saving...")
	return tui.Call(s.hub, func() (*skillsv1.SaveBundleResponse, error) {
		return s.service.SaveBundle(s.kit.Env.Ctx, request)
	}, func(*skillsv1.SaveBundleResponse) tea.Cmd {
		s.after = after
		cmds := []tea.Cmd{s.read(func() tea.Cmd { return s.hub.Done(told) })}
		if then != nil {
			cmds = append(cmds, then())
		}
		return tea.Batch(cmds...)
	})
}

// A list for ticking skills under their categories. Enter ticks or unticks the selected skill, and the last row runs the act on the ticked
// skills, which alt+n also does from any row. On a page with no act, each tick is saved at once instead and there is no last row
func (s *screen) skillTicks(title, intro, act string, ticked map[string]bool, done func(names []string) tea.Cmd) *cards.List {
	t := s.kit.Env.Theme
	// Every skill under its category with its description as a sentence, and the cells as last made, with the reading generation and the
	// theme they were made for. A tick rebuilds its own row and the last row and keeps the other rows
	var shown []*skillsv1.Skill
	var abouts []string
	var made cached
	chosen := func() []string {
		var out []string
		for _, skill := range shown {
			if ticked[skill.GetName()] {
				out = append(out, skill.GetName())
			}
		}
		return out
	}
	box := func(skill *skillsv1.Skill) []string {
		if ticked[skill.GetName()] {
			return []string{"[x]", plain(skill.GetName()), ""}
		}
		return []string{"[ ]", plain(skill.GetName()), ""}
	}
	last := func() []string { return []string{"", act, render.Dim(strs.Count(len(chosen()), "skill")+" ticked", t)} }
	var list *cards.List
	list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   title,
		Key:     Screen + ":ticks",
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Intro:   func() []string { return []string{intro} },
		Columns: []render.Column{{}, {}, {Flex: 1}},
		Rows: func() [][]string {
			if look := s.kit.Env.Theme.ID(); !made.ok || made.gen != s.gen || made.look != look {
				shown = s.ordered
				abouts = make([]string, len(shown))
				rows := make([][]string, 0, len(shown)+1)
				for i, skill := range shown {
					abouts[i] = described(skill.GetDescription())
					rows = append(rows, box(skill))
				}
				if act != "" {
					rows = append(rows, last())
				}
				made = cached{ok: true, gen: s.gen, look: look, cells: rows}
			}
			return made.cells
		},
		Group: func(i int) string {
			if i < len(shown) {
				return plain(shown[i].GetCategoryTitle())
			}
			return ""
		},
		Words: func(i int) string {
			if i < len(shown) {
				return shown[i].GetDescription()
			}
			return ""
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(shown) {
				return nil
			}
			return []string{abouts[i]}
		},
		Free: map[string]bool{"hub.add": act != ""},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			add := wm.Hint{Action: "hub.add", Label: "add"}
			switch {
			case i < 0:
				return nil
			case i >= len(shown):
				return []wm.Hint{{Action: "hub.use", Label: "add"}}
			case act == "" && ticked[shown[i].GetName()]:
				return []wm.Hint{{Action: "hub.use", Label: "untick"}}
			case act == "":
				return []wm.Hint{{Action: "hub.use", Label: "tick"}}
			case ticked[shown[i].GetName()]:
				return []wm.Hint{{Action: "hub.use", Label: "untick"}, add}
			}
			return []wm.Hint{{Action: "hub.use", Label: "tick"}, add}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				if i >= len(shown) {
					return done(chosen())
				}
				ticked[shown[i].GetName()] = !ticked[shown[i].GetName()]
				// The cached rows are copied with the ticked row and the last row's count made again, and every other row stays unchanged
				if made.ok {
					rows := slices.Clone(made.cells)
					rows[i] = box(shown[i])
					if act != "" {
						rows[len(rows)-1] = last()
					}
					made.cells = rows
				}
				l.Refresh()
				if act == "" {
					return done(chosen())
				}
				return nil
			},
			"hub.add": func(*cards.List, int) tea.Cmd {
				if act == "" {
					return nil
				}
				return done(chosen())
			},
		},
	})
	list.ToggleDetail()
	return list
}

// Bundle page row: one of its fields, or something done to it
type part struct {
	field string
	act   *act
}

// Opens a bundle's page: its skills, description and instruction, then renaming and removing it
func (s *screen) bundlePage(name string) tea.Cmd {
	return s.hub.Push(s.bundleView(name))
}

// A bundle's page, to show over the bundles
func (s *screen) bundleView(name string) *cards.List {
	t := s.kit.Env.Theme
	at := &name
	title := plain(name)
	if b := s.bundle(name); b != nil {
		title = "/" + plain(b.GetSlug())
	}
	parts := []part{{field: "skills"}, {field: "description"}, {field: "instruction"},
		{act: &act{title: "Rename", about: "Gives it another name, and so another slash command.", verb: "rename",
			run: func(l *cards.List) tea.Cmd { return s.renameBundle(l, at) }}},
		{act: &act{title: "Remove", about: "Takes the bundle and its slash command away. Its skills stay.", verb: "remove",
			run: func(l *cards.List) tea.Cmd { return s.removeBundle(l, s.bundle(*at)) }}}}
	var view *cards.List
	view = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   title,
		Glyph:   t.Glyphs.Ext,
		Key:     Screen + ":bundle:" + name,
		Context: cards.HubContext,
		Primary: "hub.use",
		// The frame's trailer shows the bundle's file.
		Status:  func() string { return plain(s.bundle(*at).GetPath()) },
		Columns: configapp.Columns,
		Rows: func() [][]string {
			b := s.bundle(*at)
			if b == nil {
				return nil
			}
			rows := make([][]string, len(parts))
			for i, p := range parts {
				if p.act != nil {
					rows[i] = []string{p.act.title, "", ""}
					continue
				}
				rows[i] = s.bundleCells(b, p.field)
			}
			return rows
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(parts) {
				return nil
			}
			if p := parts[i]; p.act != nil {
				return []string{p.act.about}
			}
			return []string{bundleAbout[parts[i].field]}
		},
		Empty: func() string { return "Bundle not found: " + plain(*at) },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(parts) {
				return nil
			}
			if p := parts[i]; p.act != nil {
				return []wm.Hint{{Action: "hub.use", Label: p.act.verb}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "change"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				if p := parts[i]; p.act != nil {
					return p.act.run(l)
				}
				return s.changeBundle(*at, parts[i].field)
			},
		},
	})
	view.ToggleDetail()
	s.views.Add(view)
	return view
}

// Notes shown under the rows for each bundle field
var bundleAbout = map[string]string{
	"skills":      "The skills its slash command loads.",
	"description": "Shown beside its slash command.",
	"instruction": "Instructions that come with the skills for the agent.",
}

// Cells for a bundle field: its name and its value
func (s *screen) bundleCells(b *skillsv1.Bundle, field string) []string {
	t := s.kit.Env.Theme
	switch field {
	case "skills":
		return []string{"Skills", render.Dim(t.Glyphs.Forward, t), strs.And(plainAll(b.GetSkills()))}
	case "description":
		return []string{"Description", "", plain(b.GetDescription())}
	}
	return []string{"Instruction", "", plain(b.GetInstruction())}
}

// Changes a bundle field. Skills are ticked, with each tick saved at once. The description or instruction is typed
func (s *screen) changeBundle(name, field string) tea.Cmd {
	b := s.bundle(name)
	if b == nil {
		return nil
	}
	keep := func(change func(r *skillsv1.SaveBundleRequest), told string, then func() tea.Cmd) tea.Cmd {
		now := s.bundle(name)
		request := &skillsv1.SaveBundleRequest{Name: now.GetName(), Skills: now.GetSkills(), Description: now.GetDescription(),
			Instruction: now.GetInstruction(), Overwrite: true}
		change(request)
		return s.saveBundle(request, told, then, nil)
	}
	switch field {
	case "skills":
		ticked := map[string]bool{}
		for _, skill := range b.GetSkills() {
			ticked[skill] = true
		}
		return s.hub.Push(s.skillTicks("Skills", "The skills /"+plain(b.GetSlug())+" loads.", "", ticked, func(names []string) tea.Cmd {
			if len(names) == 0 {
				return s.hub.Fail("A bundle loads one skill at least. Remove it instead.")
			}
			return keep(func(r *skillsv1.SaveBundleRequest) { r.Skills = names }, "/"+b.GetSlug()+" now loads "+strs.Count(len(names), "skill")+".", nil)
		}))
	case "description":
		shown := drawable(b.GetDescription())
		input := cards.Field{ID: "text", Label: "Description", Value: shown, Select: true,
			Help: "Shown beside its slash command."}
		return s.typedField("Description", input, func(text string) tea.Cmd {
			text = kept(text, shown, b.GetDescription())
			return keep(func(r *skillsv1.SaveBundleRequest) { r.Description = text }, "Saved the description of /"+b.GetSlug()+".", nil)
		})
	}
	shown := drawable(b.GetInstruction())
	input := cards.Field{ID: "text", Label: "Instruction", Value: shown, Select: true,
		Help: "Instructions that come with the skills for the agent."}
	return s.typedField("Instruction", input, func(text string) tea.Cmd {
		text = kept(text, shown, b.GetInstruction())
		return keep(func(r *skillsv1.SaveBundleRequest) { r.Instruction = text }, "Saved the instruction of /"+b.GetSlug()+".", nil)
	})
}

// Form with one typed field that may be left empty. Saving closes it and gives its answer to done
func (s *screen) typedField(title string, field cards.Field, done func(text string) tea.Cmd) tea.Cmd {
	var form *cards.Form
	form = cards.NewForm(s.kit.Env, cards.FormSpec{Title: title, Fields: []cards.Field{field}, Submit: "Save",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			return tea.Batch(s.hub.Close(form), done(strings.TrimSpace(values[field.ID])))
		}})
	return s.hub.Push(form)
}

// Gives a bundle another name from its page: kept under the new name first, then the old one taken away, a name of the same slash command
// written over the bundle in its own file. The page is then made again under the new name, which its title is
func (s *screen) renameBundle(page *cards.List, at *string) tea.Cmd {
	b := s.bundle(*at)
	if b == nil {
		return nil
	}
	shown := plain(b.GetName())
	field := cards.Field{Label: "Name", Value: shown, Select: true, Check: func(typed string) string { return s.bundleName(typed, b) },
		Help: "Its slash command is the name in lower case with dashes."}
	return s.kit.Ask(s.hub, "Rename /"+plain(b.GetSlug()), field, "Rename", func(name string) tea.Cmd {
		// A name left as it opened, safe to draw, renames nothing
		if name == shown || name == b.GetName() {
			return nil
		}
		// A name of the same slash command is the same file, so it is written over and nothing is taken away
		same := slug(name) == b.GetSlug()
		s.hub.Busy("Saving...")
		scope := s.scope()
		save := &skillsv1.SaveBundleRequest{Scope: scope, Name: name, Skills: b.GetSkills(), Description: b.GetDescription(),
			Instruction: b.GetInstruction(), Overwrite: same}
		drop := &skillsv1.DeleteBundleRequest{Scope: scope, Name: b.GetName()}
		return tui.Async(func() func() tea.Cmd {
			saved, err := s.service.SaveBundle(s.kit.Env.Ctx, save)
			var left error
			if err == nil && !same {
				_, left = s.service.DeleteBundle(s.kit.Env.Ctx, drop)
			}
			return func() tea.Cmd {
				if err != nil {
					return s.hub.Fail(lang.Reason(err))
				}
				*at = saved.GetBundle().GetName()
				note := func() tea.Cmd {
					switch {
					case left != nil:
						return s.hub.Fail("Saved /" + saved.GetBundle().GetSlug() + ", but /" + b.GetSlug() + " is still there. " + lang.Reason(left))
					case same:
						return s.hub.Done("/" + b.GetSlug() + " is now called " + saved.GetBundle().GetName() + ".")
					}
					return s.hub.Done("/" + b.GetSlug() + " is now /" + saved.GetBundle().GetSlug() + ".")
				}
				// The bundles are read again first, so the page made under the new name finds its bundle. The result note appears once the
				// page shows, and the busy note stays until then
				return s.read(func() tea.Cmd {
					if s.hub.Top() != wm.Card(page) {
						return tea.Batch(s.hub.Close(page), note())
					}
					return tea.Batch(s.hub.Swap(s.bundleView(*at)), note())
				})
			}
		})
	})
}

// removingBundle is the question asked before a bundle and its slash command go
func removingBundle(b *skillsv1.Bundle) cards.Question {
	return cards.Question{Text: "Remove /" + plain(b.GetSlug()) + "? Its slash command goes away, and its skills stay.", Verb: "Remove", Deletes: true}
}

// Removes a bundle after the question, back on the bundles
func (s *screen) removeBundle(l *cards.List, b *skillsv1.Bundle) tea.Cmd {
	if b == nil {
		return nil
	}
	l.Confirm(removingBundle(b),
		func() tea.Cmd {
			s.hub.Busy("Removing /" + plain(b.GetSlug()) + "...")
			request := &skillsv1.DeleteBundleRequest{Scope: s.scope(), Name: b.GetName()}
			return tui.Call(s.hub, func() (*skillsv1.DeleteBundleResponse, error) {
				return s.service.DeleteBundle(s.kit.Env.Ctx, request)
			}, func(*skillsv1.DeleteBundleResponse) tea.Cmd {
				cmds := []tea.Cmd{s.read(func() tea.Cmd { return s.hub.Done("Removed /" + b.GetSlug() + ".") })}
				if top, ok := s.hub.Top().(interface{ Key() string }); ok && strings.HasPrefix(top.Key(), Screen+":bundle:") {
					cmds = append(cmds, s.hub.Pop())
				}
				return tea.Batch(cmds...)
			})
		})
	return nil
}
