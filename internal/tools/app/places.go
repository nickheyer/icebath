package app

import (
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	toolsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// placesHeading heads the page group for places, which give sessions their tools, and setsHeading heads the group for toolsets built
// from other toolsets
const (
	placesHeading = "Places"
	setsHeading   = "Toolsets"
)

// PlaceOf is the argument prefix that makes the tools screen open a place page, for example place:telegram
const PlaceOf = "place:"

// spot returns the place with the given name from the last read, or nil when no place has that name
func (c *catalog) spot(name string) *toolsv1.Place {
	for _, place := range c.places {
		if place.GetName() == name {
			return place
		}
	}
	return nil
}

// setNamed returns the toolset with the given name from the last read, or nil when no toolset has that name
func (c *catalog) setNamed(name string) *toolsv1.Set {
	for _, set := range c.sets {
		if set.GetName() == name {
			return set
		}
	}
	return nil
}

// composites returns the toolsets that the page lists under the toolsets heading: every toolset built from other toolsets, shipped or
// user-made, every toolset that the user made, and every toolset with a problem
func (c *catalog) composites() []*toolsv1.Set {
	var out []*toolsv1.Set
	for _, set := range c.sets {
		if len(set.GetMembers()) > 0 || set.GetOwn() || len(set.GetProblems()) > 0 {
			out = append(out, set)
		}
	}
	return out
}

// placeCells returns the cells for a place row: the place title, a forward glyph, and the tool count with the base toolset. The count
// cell also marks a place that the user changed and counts its problems
func (c *catalog) placeCells(place *toolsv1.Place) []string {
	t := c.kit.Env.Theme
	said := strs.Count(len(place.GetTools()), "tool") + " from " + place.GetBase()
	if changed(place) {
		said += render.Dim(" · changed", t)
	}
	if len(place.GetProblems()) > 0 {
		said += render.Warm(" · "+strs.Count(len(place.GetProblems()), "problem"), t)
	}
	return []string{place.GetTitle(), render.Dim(t.Glyphs.Forward, t), said}
}

// changed reports whether the user changed the toolsets that the place gets
func changed(place *toolsv1.Place) bool {
	return place.GetBase() != place.GetBundle() || len(place.GetOn()) > 0 || len(place.GetOff()) > 0
}

// placeDetail returns the concise detail and problems for a place.
func (c *catalog) placeDetail(place *toolsv1.Place) []string {
	t := c.kit.Env.Theme
	var blocks [][]string
	if text := strs.Full(place.GetAbout()); text != "" {
		blocks = append(blocks, []string{text})
	}
	for _, problem := range place.GetProblems() {
		blocks = append(blocks, []string{render.Warm(problem, t)})
	}
	return render.Blocks(blocks...)
}

// placeFacts returns a place's labeled values: its starting toolset, and any toolsets explicitly turned on or off.
func placeFacts(place *toolsv1.Place) []render.Fact {
	var facts []render.Fact
	if base := place.GetBase(); base != "" {
		facts = append(facts, render.Fact{Label: "Starts from", Value: base})
	}
	if on := place.GetOn(); len(on) > 0 {
		facts = append(facts, render.Fact{Label: "Turned on", Value: strings.Join(on, ", ")})
	}
	if off := place.GetOff(); len(off) > 0 {
		facts = append(facts, render.Fact{Label: "Turned off", Value: strings.Join(off, ", ")})
	}
	return facts
}

// setCells returns the cells for a toolset row: the toolset name and the tool count. The count cell also marks a toolset that the user
// made and counts its problems
func (c *catalog) setCells(set *toolsv1.Set) []string {
	t := c.kit.Env.Theme
	said := strs.Count(len(set.GetTools()), "tool")
	if set.GetOwn() {
		said += render.Dim(" · yours", t)
	}
	if len(set.GetProblems()) > 0 {
		said += render.Warm(" · "+strs.Count(len(set.GetProblems()), "problem"), t)
	}
	return []string{set.GetName(), "", said}
}

// setDetail returns concise toolset details and problems.
func (c *catalog) setDetail(set *toolsv1.Set) []string {
	t := c.kit.Env.Theme
	var blocks [][]string
	if text := strs.Full(set.GetAbout()); text != "" {
		blocks = append(blocks, []string{text})
	}
	for _, problem := range set.GetProblems() {
		blocks = append(blocks, []string{render.Warm(problem, t)})
	}
	return render.Blocks(blocks...)
}

// ownSets opens the settings for the user's toolsets, where the user makes, changes or removes a toolset
func (c *catalog) ownSets() tea.Cmd {
	return c.kit.Open(configapp.Settings, profile.Join(c.profile, toolsconfig.Toolsets))
}

// spotLine is a row on a place page: a toolset with its switch for the place, or a tool that the place gets, with its source
type spotLine struct {
	set  *toolsv1.Set
	tool *toolsv1.Reached
}

// placePage opens a place page. It lists every toolset and reports whether the place gets it: enter turns the toolset on or off for the
// place, and edit makes the place start from that toolset. After the toolsets it lists every tool that the place gets, with its source.
// Remove resets the place to the shipped setup
func (c *catalog) placePage(name string) tea.Cmd {
	t := c.kit.Env.Theme
	var lines []spotLine
	var shown [][]string
	var view *cards.List
	view = cards.NewList(c.kit.Env, cards.ListSpec{
		Title:   c.placeTitle(name) + " tools",
		Glyph:   t.Glyphs.Tools,
		Key:     Screen + ":" + PlaceOf + name,
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Columns: configapp.Columns,
		Rows: func() [][]string {
			now := c.spotLines(name)
			cells := make([][]string, len(now))
			for i, l := range now {
				cells[i] = c.spotCells(name, l)
			}
			shown, lines = same(now, lines, cells, shown), now
			return shown
		},
		Group: func(i int) string {
			if lines[i].set != nil {
				return setsHeading
			}
			return "Tools"
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(lines) || lines[i].set == nil {
				return nil
			}
			return c.setDetail(lines[i].set)
		},
		Empty: func() string { return "There is no place " + name + "." },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(lines) {
				return nil
			}
			label := "turn off here"
			if l := lines[i]; l.set != nil && !c.gets(name, l.set) {
				label = "turn on here"
			}
			hints := []wm.Hint{{Action: "hub.use", Label: label}}
			if lines[i].set != nil {
				hints = append(hints, wm.Hint{Action: "hub.edit", Label: "duplicate"})
			}
			if place := c.spot(name); place != nil && changed(place) {
				hints = append(hints, wm.Hint{Action: "hub.remove", Label: "as shipped"})
			}
			return hints
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if l := lines[i]; l.set != nil {
					return c.arrange(name, &toolsv1.ArrangeRequest{Turn: []string{l.set.GetName()}, On: !c.gets(name, l.set)})
				}
				return c.arrange(name, &toolsv1.ArrangeRequest{Turn: []string{lines[i].tool.GetTool()}, On: false})
			},
			"hub.edit": func(_ *cards.List, i int) tea.Cmd {
				if l := lines[i]; l.set != nil {
					base := l.set.GetName()
					return c.arrange(name, &toolsv1.ArrangeRequest{Base: &base})
				}
				return nil
			},
			"hub.remove": func(*cards.List, int) tea.Cmd { return c.arrange(name, &toolsv1.ArrangeRequest{Reset_: true}) },
		},
	})
	view.ToggleDetail()
	c.views.Add(view)
	return c.hub.Push(view)
}

// placeTitle returns the place title for name, or name itself when the place is unknown
func (c *catalog) placeTitle(name string) string {
	if place := c.spot(name); place != nil {
		return place.GetTitle()
	}
	return name
}

// spotLines returns the current rows for a place page: every toolset, then the tools that the place gets. It returns nil when the place
// is unknown
func (c *catalog) spotLines(name string) []spotLine {
	place := c.spot(name)
	if place == nil {
		return nil
	}
	var out []spotLine
	for _, set := range c.sets {
		out = append(out, spotLine{set: set})
	}
	for _, tool := range place.GetTools() {
		out = append(out, spotLine{tool: tool})
	}
	return out
}

// gets reports whether the place gets every tool in the toolset. It is false when the place is unknown or the toolset has no tools
func (c *catalog) gets(name string, set *toolsv1.Set) bool {
	place := c.spot(name)
	if place == nil || len(set.GetTools()) == 0 {
		return false
	}
	held := map[string]bool{}
	for _, tool := range place.GetTools() {
		held[tool.GetTool()] = true
	}
	for _, tool := range set.GetTools() {
		if !held[tool] {
			return false
		}
	}
	return true
}

// spotCells returns the cells for a row on a place page. A toolset row shows On, Off or the count of toolset tools that the place gets,
// and notes when the place starts from the toolset. A tool row shows the tool title and its source
func (c *catalog) spotCells(name string, l spotLine) []string {
	t := c.kit.Env.Theme
	if l.tool != nil {
		title := l.tool.GetTool()
		for _, tool := range c.tools {
			if tool.GetName() == title {
				title = tool.GetTitle()
				break
			}
		}
		return []string{title, "", render.Dim(l.tool.GetFrom(), t)}
	}
	place := c.spot(name)
	held := 0
	for _, tool := range l.set.GetTools() {
		if place != nil && slices.ContainsFunc(place.GetTools(), func(r *toolsv1.Reached) bool { return r.GetTool() == tool }) {
			held++
		}
	}
	state := "Off"
	switch total := len(l.set.GetTools()); {
	case total > 0 && held == total:
		state = "On"
	case held > 0:
		state = fmt.Sprintf("%d of %d on", held, total)
	}
	if place != nil && l.set.GetName() == place.GetBase() {
		state += render.Dim(" · starts from it", t)
	}
	return []string{l.set.GetName(), "", state}
}

// arrange changes the place tools through the Arrange call, shows the reply text, and then reads the tools again
func (c *catalog) arrange(name string, request *toolsv1.ArrangeRequest) tea.Cmd {
	request.Profile, request.Place = c.profile, name
	c.hub.Busy("Changing the tools for " + c.placeTitle(name) + "...")
	return tui.Call(c.hub, func() (*toolsv1.ArrangeResponse, error) {
		return c.service.Arrange(c.kit.Env.Ctx, request)
	}, func(r *toolsv1.ArrangeResponse) tea.Cmd {
		return tea.Batch(c.hub.Done(r.GetSaid()), c.load())
	})
}
