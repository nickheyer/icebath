package app

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	kanbanv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/kanban/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// How often an events page reads new events while it is the top view
const eventsEvery = time.Second

// eventKinds returns the kinds of event a task records, each said in words, for the events to be narrowed to.
func eventKinds() []cards.Choice {
	choices := make([]cards.Choice, len(kanbanconfig.EventKinds))
	for i, kind := range kanbanconfig.EventKinds {
		choices[i] = cards.Choice{Value: kind, Label: strs.Capital(strings.ReplaceAll(kind, "_", " "))}
	}
	return choices
}

// Cap on how many events an events page keeps, dropping the oldest events first
const eventsKept = 1000

// Events page for the board or for one task: the newest events at once, then each new event while the page is the top view. Enter
// opens an event in full and, on the board's page, edit narrows the events by the profile their tasks go to, the tenant and the kind
func (p *page) events(task *kanbanv1.Row) tea.Cmd {
	t := p.kit.Env.Theme
	board, id, title := p.board, "", p.name()+" events"
	if task != nil {
		id, title = task.GetId(), plain(task.GetTitle())+" events"
	}
	var (
		events []*kanbanv1.Event
		// Each event's row and detail lines, made once when the event arrives, and the look they were made in
		rows    [][]string
		details [][]string
		look    theme.ID
		cursor  int64
		// Narrowing for the board's events: their tasks' profile and tenant, and the event kinds
		assignee, tenant string
		kinds            []string
		// How many times the page started over, so an older read is dropped, and whether a read for this round is running
		round   int
		reading bool
		ticking bool
		loaded  bool
		failed  error
		list    *cards.List
	)
	entire := func(e *kanbanv1.Event) []string { return eventLines(e, p.kit.Env.Theme) }
	facts := eventFacts
	// An event's payload is long text, so its row leaves it to the detail pane, which shows it in full
	cells := func(e *kanbanv1.Event) []string { return eventCells(e, task == nil, p.kit.Env.Theme) }
	// Makes the row and the lines of every event again, in the look of now
	remake := func() {
		look = p.kit.Env.Theme.ID()
		rows, details = make([][]string, len(events)), make([][]string, len(events))
		for i, e := range events {
			rows[i], details[i] = cells(e), entire(e)
		}
	}
	// Adds the events read after the events already held, keeping only the last eventsKept events, and makes the row and lines for each new
	// event once. The rows go in a new slice, so the list can tell them from the rows it held
	keep := func(fresh []*kanbanv1.Event) {
		all := slices.Concat(events, fresh)
		drop := max(0, len(all)-eventsKept)
		if look != p.kit.Env.Theme.ID() || len(rows) != len(events) {
			events = all[drop:]
			remake()
			return
		}
		made, said := make([][]string, len(fresh)), make([][]string, len(fresh))
		for i, e := range fresh {
			made[i], said[i] = cells(e), entire(e)
		}
		events, rows, details = all[drop:], slices.Concat(rows, made)[drop:], slices.Concat(details, said)[drop:]
	}
	read := func() tea.Cmd {
		if reading {
			return nil
		}
		reading = true
		at := round
		request := &kanbanv1.EventsRequest{Profile: p.profile, Board: board, Task: id, After: cursor, Assignee: assignee, Tenant: tenant,
			Kinds: slices.Clone(kinds)}
		return tui.AsyncTo(p.hub, func() func() tea.Cmd {
			got, err := p.service.Events(p.kit.Env.Ctx, request)
			return func() tea.Cmd {
				if at != round {
					return nil
				}
				reading = false
				if !loaded {
					p.hub.Quiet()
				}
				// A read without new events or a failure, after a read that did not fail either, changes nothing on the page. The first
				// failure after a good read raises its reason as a toast, so the watch's reads do not repeat it.
				changed := !loaded || err != nil || failed != nil
				told := err != nil && failed == nil
				loaded, failed = true, err
				if err == nil {
					cursor = got.GetCursor()
					if fresh := got.GetEvents(); len(fresh) > 0 {
						keep(fresh)
						changed = true
					}
				}
				if changed {
					list.Refresh()
				}
				if told {
					return p.hub.Fail(lang.Reason(err))
				}
				return nil
			}
		})
	}
	restart := func() tea.Cmd {
		round++
		events, rows, details, cursor, reading, loaded, failed = nil, nil, nil, 0, false, false, nil
		list.Refresh()
		p.hub.Busy("Reading the events...")
		return read()
	}
	// Reads the new events each little while the page is the view on top. Only the tick ends the chain and clears the flag, so a page that
	// leaves the top and comes back before the tick wakes keeps a single chain
	var tick func() tea.Cmd
	tick = func() tea.Cmd {
		return tui.Behind(func() func() tea.Cmd {
			time.Sleep(eventsEvery)
			return func() tea.Cmd {
				if !p.hub.Shown() || p.hub.Top() != wm.Card(list) {
					ticking = false
					return nil
				}
				return tea.Batch(read(), tick())
			}
		})
	}
	narrowing := func() string { return narrowed(assignee, tenant, kinds) }
	narrow := func() tea.Cmd {
		var people []cards.Choice
		for _, name := range p.assignees(assignee) {
			people = append(people, cards.Choice{Value: name, Label: plain(name)})
		}
		form := cards.NewForm(p.kit.Env, cards.FormSpec{
			Title: "Which events",
			Fields: []cards.Field{
				{ID: "assignee", Label: "Assigned to", Kind: cards.FieldChoice, Value: assignee, Choices: people, Unset: true, Says: plain},
				{ID: "tenant", Label: "Tenant", Value: tenant},
				{ID: "kinds", Label: "Event types", Kind: cards.FieldList, Value: cards.ItemsValue(kinds), Choices: eventKinds(),
					Help: "Leave empty for every kind."},
			},
			Submit: "Show",
			Pick:   p.choose,
			Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
				assignee, tenant = strings.TrimSpace(values["assignee"]), strings.TrimSpace(values["tenant"])
				kinds = cards.ItemsOf(values["kinds"])
				return tea.Batch(p.hub.PopTo(list), restart())
			},
		})
		return p.hub.Push(form)
	}
	columns := []render.Column{{}, {Flex: 1}}
	if task == nil {
		columns = slices.Insert(columns, 1, render.Column{})
	}
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   title,
		Glyph:   t.Glyphs.Card,
		Key:     "kanban.events",
		Context: cards.HubContext,
		Primary: "hub.use",
		Follow:  true,
		Columns: columns,
		// The rows made when the events arrived, returned as the same slice until new events arrive or the look changes
		Rows: func() [][]string {
			if look != p.kit.Env.Theme.ID() {
				remake()
			}
			return rows
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(details) {
				return nil
			}
			return details[i]
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(events) {
				return nil
			}
			return facts(events[i])
		},
		Status: func() string { return narrowing() + " · following new events" },
		Empty: func() string {
			if !loaded {
				// The hub's foot shows the first read's spinner.
				return ""
			}
			return tui.Waiting(loaded, failed, "No events yet.")
		},
		Free: map[string]bool{"hub.edit": task == nil, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			var hints []wm.Hint
			if i >= 0 && i < len(events) {
				hints = append(hints, wm.Hint{Action: "hub.use", Label: "open"})
			}
			if task == nil {
				hints = append(hints, wm.Hint{Action: "hub.edit", Label: "narrow"})
			}
			return hints
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(details) {
					return nil
				}
				lines, labeled := details[i], facts(events[i])
				return p.hub.Push(cards.NewPage(p.kit.Env, cards.PageSpec{Title: title, Key: "kanban.event",
					Lines: func(w int) []string { return render.Blocks(lines, render.Facts(labeled, w, p.kit.Env.Theme)) }}))
			},
			"hub.edit": func(*cards.List, int) tea.Cmd {
				if task != nil {
					return nil
				}
				return narrow()
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return restart() },
		},
		OnFocus: func(*cards.List) tea.Cmd {
			if ticking {
				return read()
			}
			ticking = true
			return tea.Batch(read(), tick())
		},
	})
	list.ToggleDetail()
	p.hub.Busy("Reading the events...")
	return p.hub.Push(list)
}

// eventLines returns the lines that show an event in full: its kind and time, its task and title, then its payload. The board, the task's
// worker and the payload wrote these words, so each reads safe to draw
func eventLines(e *kanbanv1.Event, t theme.Theme) []string {
	lines := []string{render.Heading(plain(e.GetKind()), t) + render.Dim(" · "+timeOf(e.GetAt()).Local().Format("2006-01-02 15:04:05"), t),
		strings.TrimSpace(plain(e.GetTask()) + " " + plain(e.GetTitle()))}
	if payload := carried(e); payload != "" {
		return render.Blocks(lines, strings.Split(render.Untab(drawable(payload)), "\n"))
	}
	return lines
}

// eventFacts returns an event's assignee and attempt, which the kit lays out under its lines
func eventFacts(e *kanbanv1.Event) []render.Fact {
	attempt := ""
	if e.GetRun() != 0 {
		attempt = strconv.FormatInt(e.GetRun(), 10)
	}
	return []render.Fact{{Label: "Assignee", Value: plain(e.GetAssignee())}, {Label: "Attempt", Value: attempt}}
}

// eventCells returns an event's row: when it happened and its kind, after the task's title or id on the board's events page (every), each
// safe to draw
func eventCells(e *kanbanv1.Event, every bool, t theme.Theme) []string {
	row := []string{render.Dim(timeOf(e.GetAt()).Local().Format("15:04:05"), t), plain(e.GetKind())}
	if every {
		row = slices.Insert(row, 1, plain(cmp.Or(e.GetTitle(), e.GetTask())))
	}
	return row
}

// narrowed says which of the board's events the page shows: those of the tasks for a profile and a tenant, and only some kinds, each safe
// to draw, or every event
func narrowed(assignee, tenant string, kinds []string) string {
	var parts []string
	if assignee != "" {
		parts = append(parts, "for "+plain(assignee))
	}
	if tenant != "" {
		parts = append(parts, "tenant "+plain(tenant))
	}
	if len(kinds) > 0 {
		parts = append(parts, "only "+plain(strings.Join(kinds, ", ")))
	}
	if len(parts) == 0 {
		return "every event"
	}
	return strings.Join(parts, " · ")
}

// An event's payload as JSON, empty when the payload is blank, {} or null
func carried(e *kanbanv1.Event) string {
	if payload := strings.TrimSpace(e.GetPayload()); payload != "{}" && payload != "null" {
		return payload
	}
	return ""
}
