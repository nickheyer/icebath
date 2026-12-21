package app

import (
	"cmp"
	"strings"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	toolsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// apart is the minimum number of advanced settings needed before moving them behind an Advanced row.
const apart = 3

// line represents one row on a group page.
type line struct {
	tool         *toolsv1.Tool
	setting      *configv1.Setting
	advanced     string
	section      string
	sectionTitle string
	link         *toolsv1.GroupLink
}

// enter pushes a group detail page listing its tools and settings, optionally selecting the named tool.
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
		Empty: func() string { return "Unknown tool group: " + title + "." },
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
	// Select the requested tool row when opened from a search result.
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
	refs := group.GetSectionRefs()
	if len(refs) > 0 {
		first := refs[0].GetKey()
		everyday, advanced := c.options.Section(first)
		for _, setting := range everyday {
			out = append(out, line{setting: setting})
		}
		if len(advanced) < apart || len(everyday) == 0 {
			for _, setting := range advanced {
				out = append(out, line{setting: setting})
			}
		}
	}
	for _, ref := range refs[min(1, len(refs)):] {
		key := ref.GetKey()
		everyday, advanced := c.options.Section(key)
		if len(everyday)+len(advanced) == 1 {
			if len(everyday) == 1 {
				out = append(out, line{setting: everyday[0]})
			} else {
				out = append(out, line{setting: advanced[0]})
			}
			continue
		}
		info := c.options.Info(key)
		if info != nil || ref.GetTitle() != "" || len(everyday)+len(advanced) > 0 {
			out = append(out, line{section: key, sectionTitle: cmp.Or(ref.GetTitle(), info.GetTitle(), key)})
		}
	}
	if len(refs) > 0 {
		first := refs[0].GetKey()
		if _, _, ok := c.options.Advanced(first); ok {
			out = append(out, line{advanced: first})
		}
	}
	if link := group.GetLink(); link.GetConfigSection() != "" {
		out = append(out, line{link: link})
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
		title := cmp.Or(l.sectionTitle, c.options.Info(l.section).GetTitle(), l.section)
		return []string{title, opens, render.Dim(c.inside(l.section), t)}
	case l.advanced != "":
		cells, _, _ := c.options.Advanced(l.advanced)
		return cells
	}
	return []string{cmp.Or(l.link.GetLabel(), c.options.Info(l.link.GetConfigSection()).GetTitle(), l.link.GetConfigSection()), opens, ""}
}

// lineDetail returns detail lines for a group page row, or nil for navigation rows without guidance.
func (c *catalog) lineDetail(l line) []string {
	switch {
	case l.tool != nil:
		return c.toolDetail(l.tool)
	case l.setting != nil:
		return c.options.Detail(l.setting)
	case l.link != nil:
		if guidance := strings.TrimSpace(l.link.GetGuidance()); guidance != "" {
			return []string{guidance}
		}
		return nil
	case l.section != "", l.advanced != "":
		return nil
	}
	return nil
}

// useLine handles the primary action for a row on a group page.
func (c *catalog) useLine(title string, l line) tea.Cmd {
	switch {
	case l.tool != nil:
		return c.flip(l.tool)
	case l.setting != nil:
		return c.options.Change(l.setting)
	case l.section != "":
		return c.sectionPage(l.section, l.sectionTitle)
	case l.advanced != "":
		_, open, _ := c.options.Advanced(l.advanced)
		return open()
	}
	return c.follow(l.link)
}

// sectionPage pushes a subpage for a settings section.
func (c *catalog) sectionPage(key, title string) tea.Cmd {
	t := c.kit.Env.Theme
	info := c.options.Info(key)
	var shown []*configv1.Setting
	var advanced bool
	var made [][]string
	var view *cards.List
	view = cards.NewList(c.kit.Env, cards.ListSpec{
		Title:   cmp.Or(title, info.GetTitle(), key),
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
