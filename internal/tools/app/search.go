package app

import (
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
)

// Title of the row of tool search and of the list of what it finds
const (
	searchTitle = "Tool search"
	foundTitle  = "Found by search"
)

// Cells of the row of tool search: its title and how it stands for a new session of the profile
func (c *catalog) searchCells() []string {
	s := c.searching
	// On Automatic and off, the tools fit under the size that turns it on
	state := "Off, the tools fit"
	switch {
	case s.GetFound() == 0 && s.GetWhen() != toolsconfig.SearchOff:
		state = "Not needed"
	case s.GetOn():
		state = "On, finds " + strs.Count(int(s.GetFound()), "tool")
	case s.GetWhen() == toolsconfig.SearchOff:
		state = "Off"
	}
	return []string{searchTitle, "", state}
}

// Lines under the row of tool search: how it stands and why, and how to try it
func (c *catalog) searchDetail() []string {
	lines := []string{c.searching.GetAbout()}
	if c.searching.GetFound() > 0 {
		// Whether the agent is told the names of what search finds, as Listing says
		switch c.searching.GetListing() {
		case toolsconfig.SearchOn:
			lines = append(lines, "The agent is told the names of the tools search finds, by server alone when nothing more fits.")
		case toolsconfig.SearchOff:
			lines = append(lines, "The agent is not told the names of the tools search finds, and finds them by searching alone.")
		default:
			lines = append(lines, "The agent is told the names of the tools search finds while the list of them fits its size.")
		}
		lines = append(lines, "/tools search and your words show what the agent would find.")
	}
	return lines
}

// Line under a tool about how tool search reaches it, empty for a tool sent with every message
func (c *catalog) reached(tool *toolsv1.Tool) string {
	why := tool.GetSearch()
	switch {
	case why == "":
		return ""
	case c.searching.GetOn():
		return "Found by search, not sent with every message. " + why + "."
	}
	return "Found by search once tool search is on. " + why + "."
}

// Opens the settings of tool search
func (c *catalog) searchSettings() tea.Cmd {
	return c.kit.Open(configapp.Settings, profile.Join(c.profile, toolsconfig.Search))
}

// Shows over the page what tool search finds for the words, as the agent's tool_search answers them
func (c *catalog) search(words string) tea.Cmd {
	c.hub.Busy("Searching the tools...")
	return tui.Call(c.hub, func() (*toolsv1.SearchResponse, error) {
		return c.service.Search(c.kit.Env.Ctx, &toolsv1.SearchRequest{Profile: c.profile, Queries: []string{words}})
	}, func(r *toolsv1.SearchResponse) tea.Cmd {
		var found []*toolsv1.Found
		for _, answer := range r.GetAnswers() {
			found = append(found, answer.GetTools()...)
		}
		return tea.Batch(c.hub.Done("Searched "+strs.Count(int(r.GetTotal()), "tool")+" for “"+words+"”."), c.hub.Push(c.results(words, found)))
	})
}

// List of the tools a search found, the best first, each with its group and its description under it
func (c *catalog) results(words string, found []*toolsv1.Found) *cards.List {
	t := c.kit.Env.Theme
	cells := make([][]string, len(found))
	for i, tool := range found {
		cells[i] = []string{tool.GetTitle(), render.Dim(tool.GetGroup(), t), render.Dim(tool.GetName(), t)}
	}
	return cards.NewList(c.kit.Env, cards.ListSpec{
		Title:   foundTitle,
		Glyph:   t.Glyphs.Tools,
		Key:     Screen + "-found",
		Context: cards.HubContext,
		Columns: configapp.Columns,
		Intro: func() []string {
			return []string{"What the agent's tool search finds for “" + words + "”, the best first."}
		},
		Rows: func() [][]string { return cells },
		Detail: func(i int) []string {
			return []string{strs.Full(strings.Join(strings.Fields(found[i].GetDescription()), " "))}
		},
		Empty: func() string {
			return "Tool search finds nothing for “" + words + "”. Name the service and what to do."
		},
	})
}
