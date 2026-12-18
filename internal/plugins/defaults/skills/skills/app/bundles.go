package app

import (
	"slices"
	"strings"
	"sync"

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

// Returns the cached bundle by name, or nil.
func (s *screen) bundle(name string) *skillsv1.Bundle {
	for _, b := range s.bundled {
		if b.GetName() == name {
			return b
		}
	}
	return nil
}

// Opens the Bundles subpage listing slash command bundles and an Add action.
func (s *screen) bundles() tea.Cmd {
	t := s.kit.Env.Theme
	var list *cards.List
	list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   "Bundles",
		Glyph:   t.Glyphs.Ext,
		Key:     Screen + ":bundles",
		Context: cards.HubContext,
		Primary: "hub.use",
		// Display the bundles directory in the footer.
		Status: func() string {
			if s.bundleDir == "" {
				return ""
			}
			return "Directory: " + plain(s.bundleDir)
		},
		Columns: configapp.Columns,
		Rows: func() [][]string {
			cur := s.kit.Env.Theme
			rows := make([][]string, 0, len(s.bundled)+1)
			for _, b := range s.bundled {
				rows = append(rows, bundleRow(b))
			}
			return append(rows, []string{"Add a bundle", render.Dim(cur.Glyphs.Forward, cur), ""})
		},
		Detail: func(i int) []string {
			if i >= len(s.bundled) {
				return []string{"A slash command that loads selected skills together."}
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

// Formats a bundle list row with its slash command and skill count.
func bundleRow(b *skillsv1.Bundle) []string {
	return []string{"/" + plain(b.GetSlug()), "", strs.Count(len(b.GetSkills()), "skill")}
}

// Formats detail lines for a bundle.
func bundleLines(b *skillsv1.Bundle) []string {
	lines := []string{"Loads " + strs.And(plainAll(b.GetSkills())) + "."}
	if b.GetDescription() != "" {
		lines = append(lines, described(b.GetDescription()))
	}
	return lines
}

// kept returns the original stored value if the sanitized input is unchanged, or the newly typed text.
func kept(typed, shown, stored string) string {
	if typed == strings.TrimSpace(shown) {
		return strings.TrimSpace(stored)
	}
	return typed
}

// Runs a two-step flow to create a new skill bundle and select it in the list.
func (s *screen) addBundle(list *cards.List) tea.Cmd {
	f := s.kit.Flow(s.hub, "Add a bundle")
	name := cards.Field{ID: "name", Label: "Name", Check: func(typed string) string { return s.bundleName(typed, nil) },
		Help: "Slash command uses lowercase letters with hyphens."}
	ticked := map[string]bool{}
	return f.Ask("", []cards.Field{name}, "Next", func(values map[string]string) tea.Cmd {
		named := strings.TrimSpace(values["name"])
		return f.Show(s.skillTicks("Add a bundle", "Select skills to load with /"+slug(named)+".", "Add /"+slug(named), ticked, func(names []string) tea.Cmd {
			if len(names) == 0 {
				return s.hub.Fail("Select at least one skill for the bundle.")
			}
			return s.saveBundle(&skillsv1.SaveBundleRequest{Name: named, Skills: names}, "Added /"+slug(named)+".", func() tea.Cmd { return f.End() },
				func() {
					list.Select(slices.IndexFunc(s.bundled, func(b *skillsv1.Bundle) bool { return b.GetName() == named }))
				})
		}))
	})
}

// Validates a bundle name and checks for slash command collisions with other bundles.
func (s *screen) bundleName(typed string, renamed *skillsv1.Bundle) string {
	typed = strings.TrimSpace(typed)
	switch {
	case typed == "":
		return "Give the bundle a name."
	case slug(typed) == "":
		return "Name must contain at least one letter or digit."
	}
	for _, b := range s.bundled {
		if b.GetSlug() == slug(typed) && (renamed == nil || b.GetName() != renamed.GetName()) {
			return "Bundle " + plain(b.GetName()) + " already uses /" + plain(b.GetSlug()) + "."
		}
	}
	return ""
}

// Derives a bundle's slash command slug from its name.
func slug(name string) string {
	return skills.Slug(strings.TrimSpace(name))
}

// Saves a bundle, refreshes the list, displays status, and runs optional completion callbacks.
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

// Builds a categorized skill checklist; saves immediately if act is empty, otherwise confirms via the final row or hub.add.
func (s *screen) skillTicks(title, intro, act string, ticked map[string]bool, done func(names []string) tea.Cmd) *cards.List {
	// Cached checklist rows and sanitized descriptions stamped by load generation and theme.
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
	last := func() []string {
		cur := s.kit.Env.Theme
		return []string{"", act, render.Dim(strs.Count(len(chosen()), "skill")+" ticked", cur)}
	}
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
				// Update only the toggled row and summary count in the cached slice.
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

// Row model for a bundle detail page.
type part struct {
	field string
	act   *act
}

// Opens the detail page for a bundle.
func (s *screen) bundlePage(name string) tea.Cmd {
	return s.hub.Push(s.bundleView(name))
}

// Builds the detail view for a single bundle.
func (s *screen) bundleView(name string) *cards.List {
	t := s.kit.Env.Theme
	at := &name
	title := plain(name)
	if b := s.bundle(name); b != nil {
		title = "/" + plain(b.GetSlug())
	}
	parts := []part{{field: "skills"}, {field: "description"}, {field: "instruction"},
		{act: &act{title: "Rename", about: "Renames the bundle and its slash command.", verb: "rename",
			run: func(l *cards.List) tea.Cmd { return s.renameBundle(l, at) }}},
		{act: &act{title: "Remove", about: "Removes the bundle and its slash command while keeping its skills.", verb: "remove",
			run: func(l *cards.List) tea.Cmd { return s.removeBundle(l, s.bundle(*at)) }}}}
	var view *cards.List
	view = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   title,
		Glyph:   t.Glyphs.Ext,
		Key:     Screen + ":bundle:" + name,
		Context: cards.HubContext,
		Primary: "hub.use",
		// Show the bundle file path in the footer.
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
			return []string{bundleAbout()[parts[i].field]}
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

// Detail descriptions for bundle fields, built on first use.
var bundleAbout = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"skills":      "Skills loaded by this bundle's slash command.",
		"description": "Description shown next to the slash command.",
		"instruction": "Extra instructions sent to the agent with these skills.",
	}
})

// Formats table columns for a bundle field.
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

// Opens an editor for a bundle's skills, description, or instruction.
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
		return s.hub.Push(s.skillTicks("Skills", "Skills loaded by /"+plain(b.GetSlug())+".", "", ticked, func(names []string) tea.Cmd {
			if len(names) == 0 {
				return s.hub.Fail("A bundle requires at least one skill. Remove the bundle instead.")
			}
			return keep(func(r *skillsv1.SaveBundleRequest) { r.Skills = names }, "/"+b.GetSlug()+" now loads "+strs.Count(len(names), "skill")+".", nil)
		}))
	case "description":
		shown := drawable(b.GetDescription())
		input := cards.Field{ID: "text", Label: "Description", Value: shown, Select: true,
			Help: "Description shown next to the slash command."}
		return s.typedField("Description", input, func(text string) tea.Cmd {
			text = kept(text, shown, b.GetDescription())
			return keep(func(r *skillsv1.SaveBundleRequest) { r.Description = text }, "Saved description for /"+b.GetSlug()+".", nil)
		})
	}
	shown := drawable(b.GetInstruction())
	input := cards.Field{ID: "text", Label: "Instruction", Value: shown, Select: true,
		Help: "Extra instructions sent to the agent with these skills."}
	return s.typedField("Instruction", input, func(text string) tea.Cmd {
		text = kept(text, shown, b.GetInstruction())
		return keep(func(r *skillsv1.SaveBundleRequest) { r.Instruction = text }, "Saved instruction for /"+b.GetSlug()+".", nil)
	})
}

// Shows a single-field form and passes the trimmed value to done.
func (s *screen) typedField(title string, field cards.Field, done func(text string) tea.Cmd) tea.Cmd {
	var form *cards.Form
	form = cards.NewForm(s.kit.Env, cards.FormSpec{Title: title, Fields: []cards.Field{field}, Submit: "Save",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			return tea.Batch(s.hub.Close(form), done(strings.TrimSpace(values[field.ID])))
		}})
	return s.hub.Push(form)
}

// Renames a bundle (overwriting in place if the slug is unchanged, otherwise saving the new name and deleting the old one).
func (s *screen) renameBundle(page *cards.List, at *string) tea.Cmd {
	b := s.bundle(*at)
	if b == nil {
		return nil
	}
	shown := plain(b.GetName())
	field := cards.Field{Label: "Name", Value: shown, Select: true, Check: func(typed string) string { return s.bundleName(typed, b) },
		Help: "Slash command uses lowercase letters with hyphens."}
	return s.kit.Ask(s.hub, "Rename /"+plain(b.GetSlug()), field, "Rename", func(name string) tea.Cmd {
		// Ignore unchanged names.
		if name == shown || name == b.GetName() {
			return nil
		}
		// Overwrite in place when the slug does not change.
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
						return s.hub.Fail("Saved /" + saved.GetBundle().GetSlug() + ", but failed to remove /" + b.GetSlug() + ": " + lang.Reason(left))
					case same:
						return s.hub.Done("Renamed /" + b.GetSlug() + " to " + saved.GetBundle().GetName() + ".")
					}
					return s.hub.Done("Renamed /" + b.GetSlug() + " to /" + saved.GetBundle().GetSlug() + ".")
				}
				// Refresh bundles before rebuilding the detail view so the renamed bundle exists.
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

// Builds the confirmation prompt before deleting a bundle.
func removingBundle(b *skillsv1.Bundle) cards.Question {
	return cards.Question{Text: "Remove /" + plain(b.GetSlug()) + "? Its slash command will be deleted, while its skills remain installed.", Verb: "Remove", Deletes: true}
}

// Prompts to delete a bundle and returns to the bundles list.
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
