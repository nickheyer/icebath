package app

import (
	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	packagesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/packages/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Row of the page of updates: the one that updates, or one thing an update changes under its heading
type updateRow struct {
	update bool
	group  string
	cells  []string
}

// What an update of everything does, as a clause for each part, the programs whose newest version could not be found left out
func changes(plan *packagesv1.UpdatesResponse) []string {
	var moves, clauses []string
	for _, newer := range plan.GetPrograms() {
		if newer.GetFailure() == "" {
			moves = append(moves, move(newer))
		}
	}
	if len(moves) > 0 {
		clauses = append(clauses, strs.And(moves))
	}
	if sets := plan.GetSets(); len(sets) > 0 {
		clauses = append(clauses, "install "+strs.And(sets)+" again")
	}
	if n := len(plan.GetEnvironments()); n > 0 {
		clauses = append(clauses, "update "+strs.Count(n, "Python package"))
	}
	if n := len(plan.GetNode()); n > 0 {
		clauses = append(clauses, "update "+strs.Count(n, "Node package"))
	}
	return clauses
}

// Rows of the page of updates as the plan reads
func updateRows(plan *packagesv1.UpdatesResponse, t func(string) string) []updateRow {
	var rows []updateRow
	if len(changes(plan)) > 0 {
		rows = append(rows, updateRow{update: true, cells: []string{"Update", "", "Make every change below"}})
	}
	for _, newer := range plan.GetPrograms() {
		switch {
		case newer.GetFailure() != "":
			rows = append(rows, updateRow{group: "Programs", cells: []string{newer.GetName(), t("Unknown"), strs.Full(newer.GetFailure())}})
		case newer.GetRebuilt():
			rows = append(rows, updateRow{group: "Programs", cells: []string{newer.GetName(), newer.GetNewest(), "Newer downloads of the same version"}})
		default:
			from := newer.GetPinned()
			if from == "" {
				from = "None"
			}
			rows = append(rows, updateRow{group: "Programs", cells: []string{newer.GetName(), from + " to " + newer.GetNewest(), ""}})
		}
	}
	for _, set := range plan.GetSets() {
		rows = append(rows, updateRow{group: "Reinstalls", cells: []string{set, "", "With the versions icebath pins now"}})
	}
	for _, name := range plan.GetEnvironments() {
		rows = append(rows, updateRow{group: "Python", cells: []string{name, "", "To the newest its feature allows"}})
	}
	for _, name := range plan.GetNode() {
		rows = append(rows, updateRow{group: "Node", cells: []string{name, "", "To the newest its feature allows"}})
	}
	return rows
}

// Page of what an update of everything would change, looked up with a spinner as it opens and again once the update ends, with the row that
// makes the change after asking
func (p *page) updatesPage() tea.Cmd {
	t := p.kit.Env.Theme
	var plan *packagesv1.UpdatesResponse
	var rows []updateRow
	loaded := false
	var failure error
	var view *cards.List
	lookup := func() tea.Cmd {
		p.hub.Busy("Looking up newer versions…")
		return tui.Async(func() func() tea.Cmd {
			reply, err := p.service.Updates(p.kit.Env.Ctx, &packagesv1.UpdatesRequest{Profile: p.profile})
			return func() tea.Cmd {
				// The note that says how an update went, which took the place of the spinner as its page closed, stays
				if p.hub.Waiting() {
					p.hub.Quiet()
				}
				loaded, failure, plan = true, err, reply
				view.Refresh()
				return nil
			}
		})
	}
	view = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Updates",
		Key:     Screen + ":updates",
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			if !loaded || failure != nil || len(rows) == 0 {
				return nil
			}
			return []string{"What an update of everything changes, looked up now."}
		},
		Columns: configapp.Columns,
		Rows: func() [][]string {
			rows = nil
			if plan != nil {
				rows = updateRows(plan, func(text string) string { return render.Bad(text, t) })
			}
			cells := make([][]string, len(rows))
			for i, r := range rows {
				cells[i] = r.cells
			}
			return cells
		},
		Group: func(i int) string { return rows[i].group },
		Empty: func() string { return tui.Waiting(loaded, failure, "Every program is up to date.") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(rows) || !rows[i].update {
				return []wm.Hint{}
			}
			return []wm.Hint{{Action: "hub.use", Label: "update"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				if !rows[i].update {
					return nil
				}
				l.Confirm(cards.Question{Text: strs.Capital(strs.And(changes(plan))) + "?", Verb: "Update"}, func() tea.Cmd {
					terminal := Terminal(p.kit)
					return p.kit.Job(p.hub, "Updating", func(out tui.Output) tui.Outcome {
						s, err := p.service.Update(p.kit.Env.Ctx, &packagesv1.UpdateRequest{Profile: p.profile, Terminal: terminal})
						if err != nil {
							return tui.Outcome{Err: err}
						}
						return Follow(out, s)
					}, func() tea.Cmd { return tea.Batch(p.load(false, nil), lookup()) })
				})
				return nil
			},
		},
	})
	read := lookup()
	return tea.Batch(p.hub.Push(view), read)
}
