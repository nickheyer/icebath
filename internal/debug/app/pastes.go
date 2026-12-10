package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	debugv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/debug/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// pastes manages the list view of shared debug reports pending deletion.
type pastes struct {
	r      *report
	list   *cards.List
	links  []*debugv1.Link
	loaded bool
	err    error
}

// pastes pushes the shared reports list onto the report view.
func (r *report) pastes() tea.Cmd {
	p := r.pasteList()
	return tea.Batch(r.hub.Push(p.list), p.load())
}

// openPastes opens the shared reports list screen directly.
func (r *report) openPastes() tea.Cmd {
	p := r.pasteList()
	hub, cmd := r.kit.Show(Screen, p.list)
	r.hub = hub
	return tea.Batch(cmd, p.load())
}

// deleteNow opens the shared reports list and deletes the given paste URLs.
func (r *report) deleteNow(addresses []string) tea.Cmd {
	p := r.pasteList()
	hub, cmd := r.kit.Show(Screen, p.list)
	r.hub = hub
	return tea.Batch(cmd, p.remove(addresses))
}

func (r *report) pasteList() *pastes {
	p := &pastes{r: r}
	t := r.kit.Env.Theme
	p.list = cards.NewList(r.kit.Env, cards.ListSpec{
		Title:   "Shared reports",
		Glyph:   t.Glyphs.Send,
		Key:     Screen + ".pastes",
		Context: cards.HubContext,
		Shared:  []string{pastesContext},
		Primary: "debug.address",
		Columns: []render.Column{{}, {Flex: 1, Rank: -1}, {}},
		Rows: func() [][]string {
			rows := make([][]string, len(p.links))
			for i, link := range p.links {
				rows[i] = []string{link.GetTitle(), link.GetAddress(), render.Dim(until(link), t)}
			}
			return rows
		},
		Empty: func() string {
			return tui.Waiting(p.loaded, p.err, "No shared reports yet.")
		},
		Free: map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(p.links) {
				return []wm.Hint{{Action: "hub.refresh", Label: "again"}}
			}
			return []wm.Hint{{Action: "debug.address", Label: "copy"}, {Action: "debug.delete", Label: "delete"},
				{Action: "hub.refresh", Label: "again"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"debug.address": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(p.links) {
					return nil
				}
				return tea.Batch(clip.Copy(p.links[i].GetAddress()), r.hub.Done("Copied the address."))
			},
			"debug.delete": func(l *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(p.links) {
					return nil
				}
				link := p.links[i]
				l.Confirm(cards.Question{Text: "Delete " + link.GetAddress() + " now?", Verb: "Delete", Deletes: true}, func() tea.Cmd {
					return p.remove([]string{link.GetAddress()})
				})
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return p.load() },
		},
	})
	return p
}

// load fetches pending shared pastes from the server.
func (p *pastes) load() tea.Cmd {
	r := p.r
	r.hub.Busy("Loading shared reports...")
	return tui.AsyncTo(r.hub, func() func() tea.Cmd {
		listed, err := r.service.Pending(r.kit.Env.Ctx, &debugv1.PendingRequest{})
		return func() tea.Cmd {
			r.hub.Quiet()
			p.loaded, p.err = true, err
			if err == nil {
				p.links = listed.GetLinks()
			}
			p.list.Refresh()
			if err != nil {
				return r.hub.Fail(lang.Reason(err))
			}
			return nil
		}
	})
}

// remove deletes the specified paste URLs and reloads the pending list.
func (p *pastes) remove(addresses []string) tea.Cmd {
	r := p.r
	r.hub.Busy("Deleting...")
	return tui.Call(r.hub, func() (*debugv1.DeleteResponse, error) {
		return r.service.Delete(r.kit.Env.Ctx, &debugv1.DeleteRequest{Profile: r.profile, Addresses: addresses})
	}, func(response *debugv1.DeleteResponse) tea.Cmd {
		var failed []string
		for _, deleted := range response.GetDeleted() {
			if !deleted.GetDone() {
				failed = append(failed, deleted.GetAddress()+": "+deleted.GetSaid())
			}
		}
		if len(failed) > 0 {
			return tea.Batch(r.hub.Fail(strings.Join(failed, " ")), p.load())
		}
		return tea.Batch(r.hub.Done(strs.Count(len(response.GetDeleted()), "paste")+" deleted."), p.load())
	})
}
