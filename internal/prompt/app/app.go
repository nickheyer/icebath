// Package app draws the Prompt size screen. The screen lists, part by part, everything a new session in this folder receives before the
// user types anything, for the surface that shows the session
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
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen identifies the Prompt size screen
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
	// asked counts the requested reads, and the page uses only the answer to the newest read
	asked int
	rows  []row
	// drawn keeps the row cells from the last build, together with the size, the surface and the style that produced them
	drawn struct {
		ok      bool
		size    *promptv1.SizeResponse
		failed  bool
		surface string
		look    theme.ID
		cells   [][]string
	}
}

// row is a page row: the surface that shows the session, or one prompt part under its heading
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

// table returns the row cells. It builds them again only when the size read, its failure state, the surface or the style changed, and
// otherwise returns the earlier cells, which the list treats as unchanged rows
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

// order returns the page rows: the surface, then the named prompt sections, then the parts grouped by how often they change, then the
// toolsets, largest first, and then the context files the prompt looks for. It returns nil while the size is being read, and only the surface row after a failed read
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
	for _, file := range p.size.GetContextFiles() {
		status := prompt.SourceStatus(file.GetStatus())
		name := status.Glyph() + " " + file.GetLabel()
		if note := status.Note(); note != "" {
			name += render.Dim(", "+note, t)
		}
		rows = append(rows, row{group: "Context files", name: name, size: "~" + strs.Thousands(file.GetTokens()) + " tokens"})
	}
	return rows
}

// choose lets the user pick the surface that shows the session, then reads the size again for that surface
func (p *page) choose() tea.Cmd {
	var choices []tui.Choice
	for _, surface := range prompt.Surfaces {
		choices = append(choices, tui.Choice{ID: surface.Name, Title: surface.Title})
	}
	return p.kit.PickFrom(p.hub, "Where", []string{"Where the session is shown changes what its prompt says about the reply format."}, "choose",
		choices, p.surface, func(choice tui.Choice) tea.Cmd {
			p.surface, p.size, p.failure = choice.ID, nil, nil
			p.list.Refresh()
			return p.read()
		})
}

// read asks for the prompt size of a new session in the folder on the surface, off the UI thread, while the list shows its spinner instead
// of the rows. The page drops an answer when a newer read replaced the read behind it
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
				return p.hub.Fail(lang.Reason(err))
			}
			return nil
		}
	})
}
