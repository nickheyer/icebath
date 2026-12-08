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

// Headings of the page for the places whose sessions get tools, and for the toolsets made of others
const (
	placesHeading = "Places"
	setsHeading   = "Toolsets"
)

// Start of the argument of the tools screen that opens the page of a place, such as place:telegram
const PlaceOf = "place:"

// Place of the name as last read, nil for none
func (c *catalog) spot(name string) *toolsv1.Place {
	for _, place := range c.places {
		if place.GetName() == name {
			return place
		}
	}
	return nil
}

// Toolset of the name as last read, nil for none
func (c *catalog) setNamed(name string) *toolsv1.Set {
	for _, set := range c.sets {
		if set.GetName() == name {
			return set
		}
	}
	return nil
}

// Toolsets the page lists under their heading: those made of others, shipped and the user's own, and any with something wrong
func (c *catalog) composites() []*toolsv1.Set {
	var out []*toolsv1.Set
	for _, set := range c.sets {
		if len(set.GetMembers()) > 0 || set.GetOwn() || len(set.GetProblems()) > 0 {
			out = append(out, set)
		}
	}
	return out
}

// Cells of a place's row: its title, and what it starts from with how many tools it gets, marked when a user changed it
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

// Whether a user changed what the place gets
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

// Cells of a toolset's row: its name, and how many tools it comes to or what is wrong with it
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

// Opens the settings that hold the user's own toolsets, where one is made, changed or removed
func (c *catalog) ownSets() tea.Cmd {
	return c.kit.Open(configapp.Settings, profile.Join(c.profile, toolsconfig.Toolsets))
}

// Row of a place's page: a toolset with its switch there, or a tool the place holds with where it comes from
type spotLine struct {
	set  *toolsv1.Set
	tool *toolsv1.Reached
}

// Opens the page of a place: every toolset with whether the place gets it, enter turning it on or off there and edit starting the place
// from it, then every tool the place holds with where it comes from. Remove puts the place back as shipped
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

// What a user calls the place of the name, the name itself when it is not known
func (c *catalog) placeTitle(name string) string {
	if place := c.spot(name); place != nil {
		return place.GetTitle()
	}
	return name
}

// Rows of a place's page as it stands now: every toolset, then the tools it holds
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

// Whether the place holds every tool the toolset comes to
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

// Cells of a row of a place's page: a toolset with On, Off or how many of its tools the place holds. A tool with its title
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

// Changes the tools of the place through the one function that does it, saying what it said, then reads the tools again
func (c *catalog) arrange(name string, request *toolsv1.ArrangeRequest) tea.Cmd {
	request.Profile, request.Place = c.profile, name
	c.hub.Busy("Changing the tools for " + c.placeTitle(name) + "...")
	return tui.Call(c.hub, func() (*toolsv1.ArrangeResponse, error) {
		return c.service.Arrange(c.kit.Env.Ctx, request)
	}, func(r *toolsv1.ArrangeResponse) tea.Cmd {
		return tea.Batch(c.hub.Done(r.GetSaid()), c.load())
	})
}
