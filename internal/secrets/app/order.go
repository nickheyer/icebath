package app

import (
	"slices"
	"strconv"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/secrets"
	secretsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/secrets/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// orderPage opens the store priority view where stores can be reordered within their shape group.
func (p *page) orderPage() tea.Cmd {
	t := p.kit.Env.Theme
	var sources []*secretsv1.Source
	var view *cards.List
	selectStore := func(name string) {
		if at := slices.IndexFunc(p.state.GetSources(), func(s *secretsv1.Source) bool { return s.GetName() == name }); at >= 0 {
			view.Select(at)
		}
	}
	// move swaps the selected store with its neighbor by step (-1 for up) and preserves selection.
	move := func(i, step int) tea.Cmd {
		if view.Filtered() {
			return nil
		}
		to := i + step
		if !movable(sources, i, to) {
			return nil
		}
		name := sources[i].GetName()
		var before []*secretsv1.Source
		heard := p.heard
		if p.state != nil && i < len(p.state.Sources) && to < len(p.state.Sources) {
			before = p.state.Sources
			p.state.Sources = slices.Clone(p.state.Sources)
			p.state.Sources[i], p.state.Sources[to] = p.state.Sources[to], p.state.Sources[i]
			sources = p.state.Sources
			p.refresh()
			selectStore(name)
		}
		names := make([]string, len(sources))
		for at, source := range sources {
			names[at] = source.GetName()
		}
		return p.changeWith(func() (*secretsv1.ChangeResponse, error) {
			return p.service.Reorder(p.kit.Env.Ctx, &secretsv1.ReorderRequest{Profile: p.profile, Names: names})
		}, func() tea.Cmd {
			selectStore(name)
			return nil
		}, func() tea.Cmd {
			if before != nil && p.state != nil && p.heard == heard {
				p.state.Sources = before
				sources = before
				p.refresh()
				selectStore(name)
			}
			return p.load(func() tea.Cmd {
				selectStore(name)
				return nil
			})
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
			now := p.kit.Env.Theme
			sources = p.state.GetSources()
			rows := make([][]string, len(sources))
			for i, source := range sources {
				rows[i] = []string{render.Dim(strconv.Itoa(i+1), now), source.GetLabel(), standing(source, now)}
			}
			return rows
		},
		Group: func(i int) string {
			if sources[i].GetShape() == secrets.Mapped {
				return "Mapped stores (checked first)"
			}
			return "Bulk stores"
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(sources) {
				return nil
			}
			var lines []string
			if sources[i].GetShape() == secrets.Mapped {
				lines = append(lines, "Mapped stores bind individual variables and are always checked before bulk stores.")
			} else {
				lines = append(lines, "Bulk stores load whole projects and are checked after mapped stores.")
			}
			return append(lines, p.storeAbout(sources[i])...)
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "No secret stores yet.") },
		Hints: func(l *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(sources) {
				return nil
			}
			hints := []wm.Hint{{Action: "hub.use", Label: "open"}}
			if !l.Filtered() {
				if movable(sources, i, i-1) {
					hints = append(hints, wm.Hint{Action: "hub.up", Label: "move up"})
				}
				if movable(sources, i, i+1) {
					hints = append(hints, wm.Hint{Action: "hub.down", Label: "move down"})
				}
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

// movable reports whether index i can swap with index to within the same store shape.
func movable(sources []*secretsv1.Source, i, to int) bool {
	return i >= 0 && i < len(sources) && to >= 0 && to < len(sources) && sources[i].GetShape() == sources[to].GetShape()
}
