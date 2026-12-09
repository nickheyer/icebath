package app

import (
	"strconv"

	tea "charm.land/bubbletea/v2"

	secretsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/secrets/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// orderPage opens the order in which icebath asks the stores: every store in its place, the ordered list keys to move the selected store up
// or down, and enter to open the store page
func (p *page) orderPage() tea.Cmd {
	t := p.kit.Env.Theme
	var sources []*secretsv1.Source
	var view *cards.List
	// move swaps the selected store with its neighbor, up for a step of -1, and keeps that store selected after the new order is saved
	move := func(i, step int) tea.Cmd {
		to := i + step
		if !movable(sources, i, to) {
			return nil
		}
		names := make([]string, len(sources))
		for at, source := range sources {
			names[at] = source.GetName()
		}
		names[i], names[to] = names[to], names[i]
		return p.change(func() (*secretsv1.ChangeResponse, error) {
			return p.service.Reorder(p.kit.Env.Ctx, &secretsv1.ReorderRequest{Profile: p.profile, Names: names})
		}, func() tea.Cmd {
			view.Select(to)
			return nil
		})
	}
	view = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Order",
		Glyph:   t.Glyphs.Keys,
		Key:     Screen + ":" + OrderOf,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			return []string{"First matching store supplies each variable."}
		},
		Columns: []render.Column{{}, {}, {Flex: 1}},
		Rows: func() [][]string {
			sources = p.state.GetSources()
			rows := make([][]string, len(sources))
			for i, source := range sources {
				rows[i] = []string{render.Dim(strconv.Itoa(i+1), t), source.GetLabel(), standing(source, t)}
			}
			return rows
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "No secret stores yet.") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(sources) {
				return nil
			}
			hints := []wm.Hint{{Action: "hub.use", Label: "open"}}
			if movable(sources, i, i-1) {
				hints = append(hints, wm.Hint{Action: "hub.up", Label: "move up"})
			}
			if movable(sources, i, i+1) {
				hints = append(hints, wm.Hint{Action: "hub.down", Label: "move down"})
			}
			return hints
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(sources) {
					return nil
				}
				return p.storePage(sources[i].GetName())
			},
			"hub.up":   func(_ *cards.List, i int) tea.Cmd { return move(i, -1) },
			"hub.down": func(_ *cards.List, i int) tea.Cmd { return move(i, 1) },
		},
	})
	view.ToggleDetail()
	p.watch(view)
	return p.hub.Push(view)
}

// movable reports whether the store at i can move to index to. Both stores must have the same shape, because stores that fill named
// variables always come first
func movable(sources []*secretsv1.Source, i, to int) bool {
	return i >= 0 && i < len(sources) && to >= 0 && to < len(sources) && sources[i].GetShape() == sources[to].GetShape()
}
