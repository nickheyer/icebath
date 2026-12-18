// Package app implements the Disk cleanup TUI screen for inspecting, running, and configuring cleanup of tracked agent files.
package app

import (
	"fmt"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	diskcleanupconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	diskcleanupv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/diskcleanup/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/diskcleanup/v1/diskcleanupv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the TUI screen identifier for disk cleanup.
const Screen = "diskcleanup"

const cleanupContext = "diskcleanup"

var cleanupKeys = []keys.Action{
	{ID: "diskcleanup.run", Context: cleanupContext, Label: "run", Doc: "Preview and delete files currently due for cleanup",
		Default: []string{"x"}},
}

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := diskcleanupv1connect.NewDiskCleanupServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupApp,
		Order:   72,
		Title:   "Disk cleanup",
		Short:   "Clean up temporary agent files",
		Slash:   []string{"disk-cleanup"},
		Usage:   "[@profile] [status|dry-run|run|deep|delete|track|forget ...]",
		Actions: cleanupKeys,
		Where:   map[string]string{cleanupContext: "Disk cleanup"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			return (&page{kit: kit, service: service, settings: settings, profile: name}).open(strings.TrimSpace(rest))
		},
	}}
}

// Group headings for tracked paths keyed by their scheduled action, built on first use.
var groups = sync.OnceValue(func() map[string]string {
	return map[string]string{cleanup.Auto: "Due for next cleanup", cleanup.Ask: "Requires confirmation", cleanup.Keep: "Retained until due",
		cleanup.Drop: "Excluded (dropped on next run)", cleanup.Gone: "Missing on disk"}
})

// order defines the display order of tracked path groups.
var order = []string{cleanup.Auto, cleanup.Ask, cleanup.Keep, cleanup.Drop, cleanup.Gone}

// row represents a list item: the run action, a tracked path, a setting, or the advanced settings link.
type row struct {
	run      bool
	item     *diskcleanupv1.Item
	setting  *configv1.Setting
	advanced bool
}

// page stores state for the disk cleanup TUI screen.
type page struct {
	kit      *tui.Kit
	service  diskcleanupv1connect.DiskCleanupServiceClient
	settings configv1connect.ConfigServiceClient
	// Target profile name, or empty to use the active profile.
	profile      string
	hub          *cards.Hub
	list         *cards.List
	options      *configapp.Rows
	status       *diskcleanupv1.StatusResponse
	loaded       bool
	err          error
	rows         []row
	advanced     []string
	opening      func() tea.Cmd
	asked, heard uint64
}

func (p *page) open(words string) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Disk cleanup",
		Glyph:   t.Glyphs.Hollow,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{cleanupContext},
		Primary: "hub.use",
		Columns: configapp.Columns,
		Rows: func() [][]string {
			p.rows = p.order()
			cells := make([][]string, len(p.rows))
			for i, r := range p.rows {
				cells[i] = p.cells(r)
			}
			return cells
		},
		Group: func(i int) string {
			switch r := p.rows[i]; {
			case r.run:
				return ""
			case r.item != nil:
				return groups()[r.item.GetDue()]
			}
			return "Settings"
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			return p.detail(p.rows[i])
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			if p.rows[i].run {
				return p.runFacts()
			}
			if item := p.rows[i].item; item != nil {
				return []render.Fact{{Label: "Category", Value: item.GetCategory()}, {Label: "Size", Value: cleanup.Size(item.GetSize())},
					{Label: "Age", Value: strs.Count(int(item.GetDays()), "day")}, {Label: "Created by", Value: item.GetBy()}}
			}
			return p.options.Facts(p.rows[i].setting)
		},
		Words: func(i int) string { return p.rows[i].item.GetPath() },
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "") },
		Free:  map[string]bool{"hub.refresh": true, "diskcleanup.run": true},
		Hints: p.hints,
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(p.rows) {
					return nil
				}
				r := p.rows[i]
				switch {
				case r.run:
					return p.run(l)
				case r.item != nil:
					return p.delete(l, r.item)
				case r.setting != nil:
					return p.options.Change(r.setting)
				case r.advanced && p.opening != nil:
					return p.opening()
				}
				return nil
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(p.rows) {
					return nil
				}
				switch r := p.rows[i]; {
				case r.item != nil:
					return p.forget(r.item)
				case r.setting != nil:
					return p.options.Reset(l, r.setting)
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.hub.Busy("Loading disk cleanup status...")
				return tea.Batch(p.options.Load(nil), p.load())
			},
			"diskcleanup.run": func(l *cards.List, _ int) tea.Cmd { return p.run(l) },
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.options = configapp.NewRows(p.kit, hub, p.settings, p.profile)
	p.options.Watch(p.list)
	p.hub.Busy("Loading disk cleanup status...")
	cmds := []tea.Cmd{cmd, p.options.Load(nil), p.load()}
	if words != "" {
		cmds = append(cmds, p.command(words))
	}
	return tea.Batch(cmds...)
}

// order builds the flat list of rows from the current status and settings.
func (p *page) order() []row {
	if !p.loaded {
		return nil
	}
	var rows []row
	if p.err == nil {
		rows = append(rows, row{run: true})
	}
	for _, due := range order {
		for _, item := range p.status.GetItems() {
			if item.GetDue() == due {
				rows = append(rows, row{item: item})
			}
		}
	}
	everyday, _ := p.options.Own(diskcleanupconfig.Key)
	for _, setting := range everyday {
		rows = append(rows, row{setting: setting})
	}
	p.advanced, p.opening = nil, nil
	if cells, open, ok := p.options.OwnAdvanced(diskcleanupconfig.Key); ok {
		p.advanced, p.opening = cells, open
		rows = append(rows, row{advanced: true})
	}
	return rows
}

// due counts paths scheduled for automatic deletion and totals their bytes.
func (p *page) due() (due int, freed, total int64) {
	for _, item := range p.status.GetItems() {
		total += item.GetSize()
		if item.GetDue() == cleanup.Auto {
			freed += item.GetSize()
			due++
		}
	}
	return due, freed, total
}

// runFacts returns summary metrics for the top cleanup action row.
func (p *page) runFacts() []render.Fact {
	s, last, next := p.status, "", ""
	if run := s.GetLast(); run != nil {
		last = fmt.Sprintf("%s, deleted %s", strs.Relative(run.GetAt().AsTime()), strs.Count(int(run.GetDeleted()), "path"))
	}
	if at := s.GetNext(); at != nil {
		next = at.AsTime().Local().Format(time.DateTime)
	}
	return []render.Fact{{Label: "Freed so far", Value: cleanup.Size(s.GetFreed())}, {Label: "Last run", Value: last}, {Label: "Next run", Value: next}}
}

// cells formats the table columns for row r.
func (p *page) cells(r row) []string {
	t := p.kit.Env.Theme
	switch {
	case r.run:
		_, freed, _ := p.due()
		return []string{"Clean up now", "", render.Dim("Frees "+cleanup.Size(freed), t)}
	case r.item != nil:
		item := r.item
		age := strs.Count(int(item.GetDays()), "day") + " old"
		return []string{render.CleanLine(fsx.Tilde(item.GetPath())), render.Dim(render.CleanLine(item.GetCategory()), t), render.Dim(cleanup.Size(item.GetSize())+", "+age, t)}
	case r.setting != nil:
		return p.options.Cells(r.setting)
	}
	return p.advanced
}

// detail returns detail-pane lines for the selected row.
func (p *page) detail(r row) []string {
	t := p.kit.Env.Theme
	switch {
	case r.run:
		due, freed, total := p.due()
		return []string{fmt.Sprintf("Tracking %s (%s total). Next run will delete %s and free %s.",
			strs.Count(len(p.status.GetItems()), "path"), cleanup.Size(total), strs.Count(due, "path"), cleanup.Size(freed))}
	case r.item != nil:
		lines := []string{render.CleanLine(r.item.GetPath())}
		if why := render.CleanLine(r.item.GetWhy()); why != "" {
			lines = append(lines, render.Warm("Never deleted: "+why+".", t))
		}
		return lines
	case r.setting != nil:
		return p.options.Detail(r.setting)
	}
	return nil
}

func (p *page) hints(_ *cards.List, i int) []wm.Hint {
	run := wm.Hint{Action: "diskcleanup.run"}
	if i < 0 || i >= len(p.rows) {
		return []wm.Hint{run}
	}
	switch r := p.rows[i]; {
	case r.run:
		return []wm.Hint{{Action: "hub.use", Label: "run"}}
	case r.item != nil && r.item.GetDue() != cleanup.Drop && r.item.GetDue() != cleanup.Gone:
		return []wm.Hint{{Action: "hub.use", Label: "delete"}, {Action: "hub.remove", Label: "forget"}, run}
	case r.item != nil:
		return []wm.Hint{{Action: "hub.remove", Label: "forget"}, run}
	case r.setting != nil:
		return append(p.options.Hints(r.setting), run)
	}
	return []wm.Hint{{Action: "hub.use", Label: "open"}, run}
}

// load fetches current disk cleanup status from the backend service, discarding stale responses.
func (p *page) load() tea.Cmd {
	p.asked++
	at := p.asked
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		status, err := p.service.Status(p.kit.Env.Ctx, &diskcleanupv1.StatusRequest{Profile: p.profile})
		return func() tea.Cmd {
			if at <= p.heard {
				return nil
			}
			p.heard = at
			p.hub.Quiet()
			p.loaded, p.err = true, err
			if err == nil {
				p.status = status
			}
			p.list.Refresh()
			if err != nil {
				return p.hub.Fail(lang.Reason(err))
			}
			return nil
		}
	})
}

// run prompts for confirmation and executes a cleanup of due files.
func (p *page) run(l *cards.List) tea.Cmd {
	due, freed, _ := p.due()
	if due == 0 {
		return p.hub.Done("Nothing is due now.")
	}
	l.Confirm(cards.Question{Text: "Delete " + strs.Count(due, "due path") + ", freeing " + cleanup.Size(freed) + "?",
		Verb: "Delete", Deletes: true}, func() tea.Cmd {
		p.hub.Busy("Cleaning up...")
		return tui.Call(p.hub, func() (*diskcleanupv1.RunResponse, error) {
			return p.service.Run(p.kit.Env.Ctx, &diskcleanupv1.RunRequest{Profile: p.profile})
		}, func(response *diskcleanupv1.RunResponse) tea.Cmd {
			return tea.Batch(p.said(response.GetRun()), p.load())
		})
	})
	return nil
}

// said displays a cleanup run summary toast.
func (p *page) said(run *diskcleanupv1.Run) tea.Cmd {
	text := fmt.Sprintf("Deleted %s and %s, freed %s.", strs.Count(int(run.GetDeleted()), "path"), strs.Count(int(run.GetFolders()), "empty folder"),
		cleanup.Size(run.GetFreed()))
	if failed := len(run.GetErrors()); failed > 0 {
		return p.hub.Fail(text + " " + strs.Count(failed, "deletion") + " failed. cleanup.log has the reasons.")
	}
	return p.hub.Done(text)
}

// delete prompts for confirmation and deletes a single tracked path.
func (p *page) delete(l *cards.List, item *diskcleanupv1.Item) tea.Cmd {
	if item.GetDue() == cleanup.Drop || item.GetDue() == cleanup.Gone {
		return p.hub.Fail("Cannot delete path: " + strs.Filled(item.GetWhy(), "file no longer exists") + ".")
	}
	l.Confirm(cards.Question{Text: "Delete " + fsx.Tilde(item.GetPath()) + ", " + cleanup.Size(item.GetSize()) + "?", Verb: "Delete", Deletes: true},
		func() tea.Cmd {
			p.hub.Busy("Deleting...")
			return tui.Call(p.hub, func() (*diskcleanupv1.RunResponse, error) {
				return p.service.Delete(p.kit.Env.Ctx, &diskcleanupv1.DeleteRequest{Profile: p.profile, Path: item.GetPath()})
			}, func(response *diskcleanupv1.RunResponse) tea.Cmd {
				run := response.GetRun()
				switch {
				case run.GetDeleted() > 0:
					return tea.Batch(p.hub.Done("Deleted "+fsx.Tilde(item.GetPath())+", freed "+cleanup.Size(run.GetFreed())+"."), p.load())
				case len(run.GetKept()) > 0:
					return tea.Batch(p.hub.Fail("Not deleted, and no longer tracked: "+run.GetKept()[0]), p.load())
				}
				return tea.Batch(p.said(run), p.load())
			})
		})
	return nil
}

// forget removes a path from tracking without deleting the file.
func (p *page) forget(item *diskcleanupv1.Item) tea.Cmd {
	p.hub.Busy("Forgetting...")
	return tui.Call(p.hub, func() (*diskcleanupv1.ForgetResponse, error) {
		return p.service.Forget(p.kit.Env.Ctx, &diskcleanupv1.ForgetRequest{Profile: p.profile, Path: item.GetPath()})
	}, func(*diskcleanupv1.ForgetResponse) tea.Cmd {
		return tea.Batch(p.hub.Done("Disk cleanup no longer tracks "+fsx.Tilde(item.GetPath())+"."), p.load())
	})
}

// command executes a /disk-cleanup subcommand and displays single-line output as a toast or multi-line output on a page.
func (p *page) command(words string) tea.Cmd {
	return tui.Call(p.hub, func() (*diskcleanupv1.CommandResponse, error) {
		return p.service.Command(p.kit.Env.Ctx, &diskcleanupv1.CommandRequest{Profile: p.profile, Line: words})
	}, func(response *diskcleanupv1.CommandResponse) tea.Cmd {
		said := strings.TrimSpace(render.Clean(response.GetSaid()))
		if !strings.Contains(said, "\n") {
			return tea.Batch(p.hub.Done(said), p.load())
		}
		lines := strings.Split(said, "\n")
		answer := cards.NewPage(p.kit.Env, cards.PageSpec{Title: "/disk-cleanup " + render.CleanLine(words), Key: Screen + ":said", Lines: func(int) []string {
			return lines
		}})
		return tea.Batch(p.hub.Push(answer), p.load())
	})
}
