// Prompt size in this app: what a new session in this folder is sent before anything you type, part by part, for the surface it is shown on
package app

import (
	"cmp"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	promptv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/prompt/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/prompt/v1/promptv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the prompt size
const Screen = "promptsize"

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := promptv1connect.NewPromptServiceClient(conn)
	return []tui.Screen{{
		ID:    Screen,
		Group: tui.GroupModels,
		Order: 60,
		Title: "Prompt size",
		Short: "View the session's initial context",
		Slash: []string{"size"},
		Open: func(kit *tui.Kit, _ string) tea.Cmd {
			return (&page{kit: kit, service: service, folder: kit.Env.WorkDir(), surface: prompt.Surfaces[0].Name}).open()
		},
	}}
}

// The prompt size of a new session in the folder, shown on the surface
type page struct {
	kit     *tui.Kit
	service promptv1connect.PromptServiceClient
	folder  string
	surface string
	hub     *cards.Hub
	list    *cards.List
	size    *promptv1.SizeResponse
	failure error
	// Count of the reads asked for, the newest of which alone is taken
	asked int
	rows  []row
	// Cells of the rows as last made, with the size, the surface and the style they were made for
	drawn struct {
		ok      bool
		size    *promptv1.SizeResponse
		failed  bool
		surface string
		look    theme.ID
		cells   [][]string
	}
}

// Row of the page: the surface the session is shown on, or one part of the prompt under its heading
type row struct {
	group, name, count, size string
	surface                  bool
}

func (p *page) open() tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Prompt size",
		Glyph:   t.Glyphs.Metrics,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		// The intro is static and the sizes sit in the frame's trailer, so no row moves when the size is read
		Intro:   func() []string { return []string{"Text sent to each new session before your first message."} },
		Status:  p.status,
		Columns: []render.Column{{Flex: 1}, {Right: true}, {Right: true}},
		Rows:    p.table,
		Group:   func(i int) string { return p.rows[i].group },
		// The rows are none only while the size is read, which the list says beside a spinner
		Empty: func() string { return tui.Waiting(p.size != nil || p.failure != nil, p.failure, "") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i >= 0 && i < len(p.rows) && p.rows[i].surface {
				return []wm.Hint{{Action: "hub.use", Label: "change"}}
			}
			return []wm.Hint{}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(p.rows) || !p.rows[i].surface {
					return nil
				}
				return p.choose()
			},
		},
	})
	p.hub = p.kit.Hub(Screen, p.list)
	return tea.Batch(p.kit.WM.ShowOverlay(p.hub), p.read())
}

// status returns the frame's trailer: the model, the total size a session here is sent, its instructions in bytes and characters, and its
// tool descriptions. It is empty while the size is read, and after a failed read, because a toast says why it failed.
func (p *page) status() string {
	size := p.size
	if size == nil {
		return ""
	}
	return strings.Join([]string{cmp.Or(size.GetModel(), "No model set"), strs.Size(float64(size.GetBytes()+size.GetToolBytes())) + " in all",
		strs.Size(float64(size.GetBytes())) + " of instructions in " + strs.Counted(float64(size.GetChars()), "characters"),
		strs.Size(float64(size.GetToolBytes())) + " for " + strs.Count(int(size.GetTools()), "tool")}, " · ")
}

// Cells of the rows, made again only once the size read, the surface or the style changed. Otherwise the very cells made before, which the
// list takes as rows that did not change
func (p *page) table() [][]string {
	look, d := p.kit.Env.Theme.ID(), &p.drawn
	if d.ok && d.size == p.size && d.failed == (p.failure != nil) && d.surface == p.surface && d.look == look {
		return d.cells
	}
	p.rows = p.order()
	cells := make([][]string, len(p.rows))
	for i, r := range p.rows {
		cells[i] = []string{r.name, r.count, r.size}
	}
	d.ok, d.size, d.failed, d.surface, d.look, d.cells = true, p.size, p.failure != nil, p.surface, look, cells
	return cells
}

// Rows of the page: the surface, then the parts that say what they are, the parts by how often they change, and the tools largest first;
// none while the size is read
func (p *page) order() []row {
	if p.size == nil && p.failure == nil {
		return nil
	}
	t := p.kit.Env.Theme
	rows := []row{{group: "Session", name: "Where", size: prompt.SurfaceTitle(p.surface), surface: true}}
	if p.size == nil {
		return rows
	}
	for _, part := range p.size.GetSections() {
		rows = append(rows, row{group: "Parts", name: part.GetName(), size: strs.Size(float64(part.GetBytes()))})
	}
	for _, part := range p.size.GetTiers() {
		name := part.GetName()
		if tier, ok := prompt.TierNamed(name); ok {
			name = tier.Changes() + render.Dim(", "+tier.Holds(), t)
		}
		rows = append(rows, row{group: "Changes", name: name, size: strs.Size(float64(part.GetBytes()))})
	}
	for _, set := range p.size.GetToolsets() {
		rows = append(rows, row{group: "Tools", name: set.GetName(), count: strs.Count(int(set.GetTools()), "tool"), size: strs.Size(float64(set.GetBytes()))})
	}
	return rows
}

// Picks the surface the session is shown on, then reads the size again for it
func (p *page) choose() tea.Cmd {
	var choices []tui.Choice
	for _, surface := range prompt.Surfaces {
		choices = append(choices, tui.Choice{ID: surface.Name, Title: surface.Title})
	}
	return p.kit.PickFrom(p.hub, "Where", []string{"Where the session is shown changes what its prompt says of how replies show."}, "choose",
		choices, p.surface, func(choice tui.Choice) tea.Cmd {
			p.surface, p.size, p.failure = choice.ID, nil, nil
			p.list.Refresh()
			return p.read()
		})
}

// Reads the size of the prompt a session in the folder starts with on the surface, off the UI thread, the list turning its spinner in
// place of the rows meanwhile. An answer to a read that a newer one replaced is dropped
func (p *page) read() tea.Cmd {
	surface := p.surface
	p.asked++
	asked := p.asked
	return tui.Async(func() func() tea.Cmd {
		response, err := p.service.Size(p.kit.Env.Ctx, &promptv1.SizeRequest{Directory: p.folder, Platform: surface})
		return func() tea.Cmd {
			if asked != p.asked {
				return nil
			}
			p.size, p.failure = response, err
			p.list.Refresh()
			if err != nil {
				return p.hub.Fail(tui.Reason(err))
			}
			return nil
		}
	})
}
