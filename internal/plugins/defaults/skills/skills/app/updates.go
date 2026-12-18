package app

import (
	"cmp"
	"sync"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	skillsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Display labels for hub update check statuses, built on first use
var checkWords = sync.OnceValue(func() map[string]string {
	return map[string]string{"up_to_date": "Up to date", "update_available": "Update available", "unavailable": "Can't be checked",
		"orphaned": "Folder missing", "invalid_install": "Install is broken"}
})

// Detail descriptions for orphaned or broken install records, keyed by status and built on first use
var leftWords = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"orphaned":        "Skill folder is missing; only the install record remains.",
		"invalid_install": "Install record points outside the skills directory; removing the record leaves files untouched.",
	}
})

// Confirmation details for removing orphaned install records; omitted statuses cannot be removed, built on first use.
var forgetWords = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"orphaned":        "Its folder is already missing.",
		"invalid_install": "Its files will remain untouched.",
	}
})

// updates opens the Updates subpage to check hub skill versions, clean orphaned records, and run updates or audits.
func (s *screen) updates() tea.Cmd {
	t := s.kit.Env.Theme
	var (
		// Latest update check records and lookup map by skill name
		records  []*skillsv1.UpdateCheck
		recordOf map[string]*skillsv1.UpdateCheck
		loaded   bool
		list     *cards.List
		// Request/response counters so stale check responses are ignored
		asked, answers int
	)
	// Returns install records for skills missing from the current listing.
	left := func(shown []*skillsv1.Skill) []*skillsv1.UpdateCheck {
		have := make(map[string]bool, len(shown))
		for _, skill := range shown {
			have[skill.GetName()] = true
		}
		var out []*skillsv1.UpdateCheck
		for _, record := range records {
			if !have[record.GetName()] {
				out = append(out, record)
			}
		}
		return out
	}
	// Re-check update status on focus whenever an update ran from a child skill page.
	seen := s.updated
	check := func() tea.Cmd {
		seen = s.updated
		s.hub.Busy("Checking for updates...")
		asked++
		request, mine := &skillsv1.CheckRequest{Scope: s.scope()}, asked
		return tui.Async(func() func() tea.Cmd {
			response, err := s.service.Check(s.kit.Env.Ctx, request)
			return func() tea.Cmd {
				if mine != asked {
					return nil
				}
				// Keep active non-busy status notes visible.
				if s.hub.Waiting() {
					s.hub.Quiet()
				}
				loaded = true
				records = response.GetSkills()
				recordOf = make(map[string]*skillsv1.UpdateCheck, len(records))
				for _, c := range records {
					recordOf[c.GetName()] = c
				}
				answers++
				list.Refresh()
				if err != nil {
					return s.hub.Fail(lang.Reason(err))
				}
				return nil
			}
		})
	}
	// Reload skills and re-check update status after an update completes.
	again := func() tea.Cmd {
		loaded = false
		return tea.Batch(s.reload(), check())
	}
	acts := []*act{
		{title: "Update every skill", about: "Updates all hub skills except those with local edits.", verb: "update",
			run: func(*cards.List) tea.Cmd { return s.update("", false, again) }},
		{title: "Update over your changes", about: "Updates all hub skills, overwriting local edits.", verb: "update",
			run: func(*cards.List) tea.Cmd { return s.update("", true, again) }},
		{title: "Scan", about: "Re-runs security and deep Python scans on all hub skills.", verb: "scan",
			run: func(*cards.List) tea.Cmd { return s.audit("") }},
	}
	var shown []*skillsv1.Skill
	var gone []*skillsv1.UpdateCheck
	// Cached row cells and their invalidation key.
	var made struct {
		ok           bool
		gen, answers int
		loaded       bool
		look         theme.ID
		cells        [][]string
	}
	fill := func() [][]string {
		cur := s.kit.Env.Theme
		look := cur.ID()
		if made.ok && made.gen == s.gen && made.answers == answers && made.loaded == loaded && made.look == look {
			return made.cells
		}
		shown = s.hubSkills()
		gone = left(shown)
		rows := make([][]string, 0, len(shown)+len(gone)+len(acts))
		for _, skill := range shown {
			state := render.Dim("Checking...", cur)
			if loaded {
				state = s.checkState(recordOf[skill.GetName()].GetStatus())
			}
			rows = append(rows, []string{plain(skill.GetName()), "", state})
		}
		for _, record := range gone {
			rows = append(rows, []string{plain(record.GetName()), "", s.checkState(record.GetStatus())})
		}
		if len(shown) > 0 {
			for _, a := range acts {
				rows = append(rows, []string{a.title, "", ""})
			}
		}
		made.ok, made.gen, made.answers, made.loaded, made.look, made.cells = true, s.gen, answers, loaded, look, rows
		return rows
	}
	list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   "Updates",
		Glyph:   t.Glyphs.Ext,
		Key:     Screen + ":updates",
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro:   func() []string { return []string{"The skills you installed from the skill hub."} },
		Columns: configapp.Columns,
		Rows:    fill,
		// Keep the loading indicator active until both local skills and update checks finish.
		Empty: func() string { return tui.Waiting(loaded && s.loaded, s.err, "No hub skills yet.") },
		Detail: func(i int) []string {
			switch {
			case i < 0:
				return nil
			case i < len(shown):
				return []string{described(shown[i].GetDescription())}
			case i < len(shown)+len(gone):
				return []string{cmp.Or(leftWords()[gone[i-len(shown)].GetStatus()], "This skill is no longer installed.")}
			}
			return []string{acts[i-len(shown)-len(gone)].about}
		},
		Facts: func(i int) []render.Fact {
			var record *skillsv1.UpdateCheck
			switch {
			case i < 0:
				return nil
			case i < len(shown):
				record = recordOf[shown[i].GetName()]
			case i < len(shown)+len(gone):
				record = gone[i-len(shown)]
			}
			if record == nil {
				return nil
			}
			source := ""
			if i < len(shown) {
				source = registry(record.GetSource())
			}
			return []render.Fact{{Label: "From", Value: source}, {Label: "Identifier", Value: plain(record.GetIdentifier())}}
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch {
			case i < 0:
				return nil
			case i < len(shown):
				return []wm.Hint{{Action: "hub.use", Label: "open"}}
			case i < len(shown)+len(gone):
				if forgetWords()[gone[i-len(shown)].GetStatus()] != "" {
					return []wm.Hint{{Action: "hub.use", Label: "remove"}}
				}
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: acts[i-len(shown)-len(gone)].verb}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				switch {
				case i < len(shown):
					return s.skillPage(shown[i].GetName())
				case i < len(shown)+len(gone):
					if record := gone[i-len(shown)]; forgetWords()[record.GetStatus()] != "" {
						return s.forget(l, record.GetName(), forgetWords()[record.GetStatus()], again)
					}
					return nil
				}
				return acts[i-len(shown)-len(gone)].run(l)
			},
		},
		OnFocus: func(*cards.List) tea.Cmd {
			if seen == s.updated {
				return nil
			}
			loaded = false
			list.Refresh()
			return check()
		},
	})
	list.ToggleDetail()
	s.views.Add(list)
	return tea.Batch(s.hub.Push(list), check())
}

// Returns cached hub-installed skills (read-only).
func (s *screen) hubSkills() []*skillsv1.Skill { return s.fromHub }

// Styles a hub skill update status string.
func (s *screen) checkState(status string) string {
	t := s.kit.Env.Theme
	said := cmp.Or(checkWords()[status], "Can't be checked")
	switch status {
	case "update_available":
		return render.Warm(said, t)
	case "up_to_date":
		return render.Good(said, t)
	case "":
		return render.Dim(said, t)
	}
	return render.Bad(said, t)
}

// forgetting builds the confirmation prompt before removing an orphaned install record.
func forgetting(name, files string) cards.Question {
	return cards.Question{Text: "Remove the install record for " + plain(name) + "? " + files, Verb: "Remove"}
}

// Prompts to remove an orphaned install record and runs then on success.
func (s *screen) forget(l *cards.List, name, files string, then func() tea.Cmd) tea.Cmd {
	l.Confirm(forgetting(name, files), func() tea.Cmd {
		s.hub.Busy("Removing the install record for " + plain(name) + "...")
		request := &skillsv1.UninstallRequest{Scope: s.scope(), Name: name}
		return tui.Call(s.hub, func() (*skillsv1.UninstallResponse, error) {
			return s.service.Uninstall(s.kit.Env.Ctx, request)
		}, func(response *skillsv1.UninstallResponse) tea.Cmd {
			if !response.GetOk() {
				return s.hub.Fail(response.GetMessage())
			}
			// Trigger follow-up reload first so the completion toast applied afterwards stays visible.
			next := then()
			return tea.Batch(next, s.hub.Done("Removed the install record for "+name+"."))
		})
	})
	return nil
}
