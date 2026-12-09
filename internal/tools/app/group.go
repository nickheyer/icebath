package app

import (
	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	toolsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// apart is the advanced settings count at which a group page moves the first section's advanced settings behind an Advanced row. With
// fewer, or when the section has no other settings, the page lists them last among the options.
const apart = 3

// line is one row on a group page: a tool switch, a group option, the advanced options row for the first section, a row that opens
// another option section, or the row that opens the group's settings area.
type line struct {
	tool     *toolsv1.Tool
	setting  *configv1.Setting
	advanced string
	section  string
	area     string
}

// enter opens the page for a group: a switch for each tool, the options from the first section, a row for each other section, the
// advanced options row for the first section, and the row that opens the group's settings area. A section with a single setting shows
// that setting in place of a section row. When tool is set, the page selects that tool row.
func (c *catalog) enter(group *toolsv1.Group, tool string) tea.Cmd {
	t := c.kit.Env.Theme
	title := group.GetTitle()
	var lines []line
	var shown [][]string
	var view *cards.List
	view = cards.NewList(c.kit.Env, cards.ListSpec{
		Title:   title,
		Glyph:   t.Glyphs.Tools,
		Key:     Screen + ":" + title,
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: configapp.Columns,
		Rows: func() [][]string {
			now := c.lines(title)
			cells := make([][]string, len(now))
			for i, l := range now {
				cells[i] = c.lineCells(l)
			}
			shown, lines = same(now, lines, cells, shown), now
			return shown
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(lines) {
				return nil
			}
			return c.lineDetail(lines[i])
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(lines) {
				return nil
			}
			return c.options.Facts(lines[i].setting)
		},
		Empty: func() string { return "There is no tool group " + title + "." },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(lines) {
				return nil
			}
			switch l := lines[i]; {
			case l.tool != nil && l.tool.GetDisabled():
				return []wm.Hint{{Action: "hub.use", Label: "enable"}}
			case l.tool != nil:
				return []wm.Hint{{Action: "hub.use", Label: "disable"}}
			case l.setting != nil:
				return c.options.Hints(l.setting)
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd { return c.useLine(title, lines[i]) },
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if setting := lines[i].setting; setting != nil {
					return c.options.Reset(l, setting)
				}
				return nil
			},
		},
	})
	view.ToggleDetail()
	c.options.Watch(view)
	c.views.Add(view)
	cmd := c.hub.Push(view)
	// A Settings search that found a tool opens its group with the tool name, and the page selects that tool row
	if tool != "" {
		view.Refresh()
		for i, l := range lines {
			if l.tool.GetName() == tool {
				view.Select(i)
			}
		}
	}
	return cmd
}

// lines returns the current rows on a group page, or nil when the group is missing.
func (c *catalog) lines(title string) []line {
	group := c.group(title)
	if group == nil {
		return nil
	}
	var out []line
	for _, tool := range c.toolsOf(title) {
		out = append(out, line{tool: tool})
	}
	sections := group.GetSections()
	if len(sections) > 0 {
		everyday, advanced := c.options.Section(sections[0])
		for _, setting := range everyday {
			out = append(out, line{setting: setting})
		}
		if len(advanced) < apart || len(everyday) == 0 {
			for _, setting := range advanced {
				out = append(out, line{setting: setting})
			}
		}
	}
	for _, key := range sections[min(1, len(sections)):] {
		if info := c.options.Info(key); info != nil {
			everyday, advanced := c.options.Section(key)
			if len(everyday)+len(advanced) == 1 {
				if len(everyday) == 1 {
					out = append(out, line{setting: everyday[0]})
				} else {
					out = append(out, line{setting: advanced[0]})
				}
				continue
			}
			out = append(out, line{section: key})
		}
	}
	if len(sections) > 0 {
		if _, _, ok := c.options.Advanced(sections[0]); ok {
			out = append(out, line{advanced: sections[0]})
		}
	}
	if group.GetArea() != "" && c.options.Info(group.GetArea()) != nil {
		out = append(out, line{area: group.GetArea()})
	}
	return out
}

// lineCells returns the cells for a row on a group page.
func (c *catalog) lineCells(l line) []string {
	t := c.kit.Env.Theme
	opens := render.Dim(t.Glyphs.Forward, t)
	switch {
	case l.tool != nil:
		return []string{l.tool.GetTitle(), "", toolState(l.tool, t)}
	case l.setting != nil:
		return c.options.Cells(l.setting)
	case l.section != "":
		return []string{c.options.Info(l.section).GetTitle(), opens, render.Dim(c.inside(l.section), t)}
	case l.advanced != "":
		cells, _, _ := c.options.Advanced(l.advanced)
		return cells
	}
	return []string{c.options.Info(l.area).GetTitle(), opens, ""}
}

// lineDetail returns the detail lines for the current row on a group page. Section, advanced and area rows have no detail.
func (c *catalog) lineDetail(l line) []string {
	switch {
	case l.tool != nil:
		return c.toolDetail(l.tool)
	case l.setting != nil:
		return c.options.Detail(l.setting)
	case l.section != "", l.advanced != "", l.area != "":
		return nil
	}
	return nil
}

// useLine runs the Enter action for a row on a group page: it flips a tool, changes a setting, or opens a section page, the advanced
// options or the group's settings area.
func (c *catalog) useLine(title string, l line) tea.Cmd {
	switch {
	case l.tool != nil:
		return c.flip(l.tool)
	case l.setting != nil:
		return c.options.Change(l.setting)
	case l.section != "":
		return c.sectionPage(l.section)
	case l.advanced != "":
		_, open, _ := c.options.Advanced(l.advanced)
		return open()
	}
	if group := c.group(title); group != nil {
		return c.area(group)
	}
	return nil
}

// sectionPage opens an option section over the group page: the section settings, with the advanced settings in place while they are few
// and behind an Advanced row when they are many.
func (c *catalog) sectionPage(key string) tea.Cmd {
	t := c.kit.Env.Theme
	info := c.options.Info(key)
	var shown []*configv1.Setting
	var advanced bool
	var made [][]string
	var view *cards.List
	view = cards.NewList(c.kit.Env, cards.ListSpec{
		Title:   info.GetTitle(),
		Glyph:   t.Glyphs.Settings,
		Key:     Screen + ":" + key,
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Columns: configapp.Columns,
		Rows: func() [][]string {
			everyday, rare := c.options.Section(key)
			now := everyday
			_, _, advanced = c.options.Advanced(key)
			if !advanced {
				now = append(now, rare...)
			}
			cells := make([][]string, 0, len(now)+1)
			for _, setting := range now {
				cells = append(cells, c.options.Cells(setting))
			}
			if advanced {
				row, _, _ := c.options.Advanced(key)
				cells = append(cells, row)
			}
			made, shown = same(now, shown, cells, made), now
			return made
		},
		Detail: func(i int) []string {
			if i >= len(shown) {
				return nil
			}
			return c.options.Detail(shown[i])
		},
		Facts: func(i int) []render.Fact {
			if i >= len(shown) {
				return nil
			}
			return c.options.Facts(shown[i])
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 {
				return nil
			}
			if i >= len(shown) {
				return []wm.Hint{{Action: "hub.use", Label: "open"}}
			}
			return c.options.Hints(shown[i])
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i >= len(shown) {
					_, open, _ := c.options.Advanced(key)
					return open()
				}
				return c.options.Change(shown[i])
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i >= len(shown) {
					return nil
				}
				return c.options.Reset(l, shown[i])
			},
		},
	})
	view.ToggleDetail()
	c.options.Watch(view)
	return c.hub.Push(view)
}
