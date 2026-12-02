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

// Toolsets the page lists under their heading: those made of others, shipped and the person's own, and any with something wrong
func (c *catalog) composites() []*toolsv1.Set {
	var out []*toolsv1.Set
	for _, set := range c.sets {
		if len(set.GetMembers()) > 0 || set.GetOwn() || len(set.GetProblems()) > 0 {
			out = append(out, set)
		}
	}
	return out
}

// Cells of a place's row: its title, and what it starts from with how many tools it gets, marked when a person changed it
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

// Whether a person changed what the place gets
func changed(place *toolsv1.Place) bool {
	return place.GetBase() != place.GetBundle() || len(place.GetOn()) > 0 || len(place.GetOff()) > 0
}

// Lines under the list about a place
func (c *catalog) placeDetail(place *toolsv1.Place) []string {
	t := c.kit.Env.Theme
	lines := []string{strs.Full(place.GetAbout())}
	lines = append(lines, "Starts from "+place.GetBase()+".")
	if place.GetBase() != place.GetBundle() {
		lines[len(lines)-1] = fmt.Sprintf("Starts from %s, in place of %s, which it comes with.", place.GetBase(), place.GetBundle())
	}
	if !place.GetOpen() {
		lines = append(lines, "Takes nothing else: no toolset of a plugin or a server is added.")
	}
	if on := place.GetOn(); len(on) > 0 {
		lines = append(lines, "Turned on here: "+strings.Join(on, ", ")+".")
	}
	if off := place.GetOff(); len(off) > 0 {
		lines = append(lines, "Turned off here: "+strings.Join(off, ", ")+".")
	}
	for _, problem := range place.GetProblems() {
		lines = append(lines, render.Warm(problem, t))
	}
	return lines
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

// Lines under the list about a toolset: what it is for, what it is made of and what is wrong with it
func (c *catalog) setDetail(set *toolsv1.Set) []string {
	t := c.kit.Env.Theme
	var lines []string
	if about := set.GetAbout(); about != "" {
		lines = append(lines, strs.Full(about))
	}
	if members := set.GetMembers(); len(members) > 0 {
		lines = append(lines, "Made of "+strings.Join(members, ", ")+".")
	}
	switch {
	case set.GetOff():
		lines = append(lines, "Off on every place until you turn it on there.")
	case set.GetLoose():
		lines = append(lines, "A toolset of a plugin or a server, which every place that takes those gets without being named.")
	}
	for _, problem := range set.GetProblems() {
		lines = append(lines, render.Warm(problem, t))
	}
	return lines
}

// Opens the settings that hold the person's own toolsets, where one is made, changed or removed
func (c *catalog) ownSets() tea.Cmd {
	return c.kit.Open(configapp.Settings, profile.Join(c.profile, toolsconfig.Toolsets))
}

// Row of a place's page: a toolset with its switch there, or a tool the place holds with where it comes from
type spotLine struct {
	set  *toolsv1.Set
	tool *toolsv1.Reached
}

// Opens the page of a place: every toolset with whether the place gets it, enter turning it on or off there and edit starting the place
// from it, then every tool the place holds with where it comes from; remove puts the place back as shipped
func (c *catalog) placePage(name string) tea.Cmd {
	t := c.kit.Env.Theme
	var lines []spotLine
	var shown [][]string
	var view *cards.List
	view = cards.NewList(c.kit.Env, cards.ListSpec{
		Title:   "Tools of " + c.placeTitle(name),
		Glyph:   t.Glyphs.Tools,
		Key:     Screen + ":" + PlaceOf + name,
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Search:  "Search toolsets and tools",
		Intro: func() []string {
			if place := c.spot(name); place != nil {
				return c.placeDetail(place)
			}
			return nil
		},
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
			if i < 0 || i >= len(lines) {
				return nil
			}
			if l := lines[i]; l.set != nil {
				return c.setDetail(l.set)
			}
			return []string{lines[i].tool.GetFrom() + "."}
		},
		Empty: func() string { return "No place is called " + name + " now." },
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
				hints = append(hints, wm.Hint{Action: "hub.edit", Label: "start from it"})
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

// What a person calls the place of the name, the name itself when it is not known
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

// Cells of a row of a place's page: a toolset with On, Off or how many of its tools the place holds; a tool with its title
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
	c.hub.Busy("Changing the tools of " + c.placeTitle(name) + "…")
	return tui.Call(c.hub, func() (*toolsv1.ArrangeResponse, error) {
		return c.service.Arrange(c.kit.Env.Ctx, request)
	}, func(r *toolsv1.ArrangeResponse) tea.Cmd {
		return tea.Batch(c.hub.Done(r.GetSaid()), c.load())
	})
}
