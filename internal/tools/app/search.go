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

// Titles for the tool search settings row and search results subpage.
const (
	searchTitle = "Tool search"
	foundTitle  = "Found by search"
)

// searchCells formats the table columns for the tool search summary row.
func (c *catalog) searchCells() []string {
	s := c.searching
	// In Automatic mode, tool search stays off when the catalog fits below the threshold.
	state := "Off: catalog fits"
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

// searchDetail summarizes tool search status concisely.
func (c *catalog) searchDetail() []string {
	if about := strs.Full(c.searching.GetAbout()); about != "" {
		return []string{about}
	}
	return nil
}

// reached explains when tool search hides a tool from the active catalog.
func (c *catalog) reached(tool *toolsv1.Tool) string {
	if !c.searching.GetOn() || tool.GetSearch() == "" {
		return ""
	}
	return "Loaded on demand via tool search."
}

// searchSettings opens the Tool search settings section.
func (c *catalog) searchSettings() tea.Cmd {
	return c.kit.Open(configapp.Settings, profile.Join(c.profile, toolsconfig.Search))
}

// search queries the Search RPC and opens a subpage with matching tools.
func (c *catalog) search(words string) tea.Cmd {
	note := c.hub.Busy("Searching tools...")
	return tui.Call(c.hub, func() (*toolsv1.SearchResponse, error) {
		return c.service.Search(c.kit.Env.Ctx, &toolsv1.SearchRequest{Profile: c.profile, Queries: []string{words}})
	}, func(r *toolsv1.SearchResponse) tea.Cmd {
		c.hub.Over(note)
		var found []*toolsv1.Found
		for _, answer := range r.GetAnswers() {
			found = append(found, answer.GetTools()...)
		}
		return c.hub.Push(c.results(words, found, int(r.GetTotal())))
	})
}

// results builds the subpage listing matched tools and total searched count.
func (c *catalog) results(words string, found []*toolsv1.Found, total int) *cards.List {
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
		Status:  func() string { return "Searched " + strs.Count(total, "tool") },
		Rows:    func() [][]string { return cells },
		Detail: func(i int) []string {
			name := found[i].GetName()
			for _, tool := range c.tools {
				if tool.GetName() == name {
					if about := strs.Full(tool.GetAbout()); about != "" {
						return []string{about}
					}
					break
				}
			}
			desc := strings.Join(strings.Fields(found[i].GetDescription()), " ")
			if first, _, ok := strings.Cut(desc, ". "); ok && first != "" {
				desc = first
			}
			if len(desc) > 120 {
				desc = strings.TrimSpace(desc[:117]) + "..."
			}
			if desc == "" {
				return nil
			}
			return []string{strs.Full(desc)}
		},
		Empty: func() string { return "No matches yet." },
	})
}
