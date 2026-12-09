package app

import (
	"cmp"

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

// Labels for a hub skill's update status against its source
var checkWords = map[string]string{"up_to_date": "Up to date", "update_available": "Update available", "unavailable": "Can't be checked",
	"orphaned": "Folder missing", "invalid_install": "Install is broken"}

// Detail text for an install record with no matching skill, keyed by the record's status
var leftWords = map[string]string{
	"orphaned":        "Its folder is missing, so only its install record is left.",
	"invalid_install": "Its install record points outside your skills folder, so removing the record leaves its files untouched.",
}

// Question text shown before removing an install record with no matching skill, keyed by the record's status. A status missing here
// means the record can't be removed
var forgetWords = map[string]string{
	"orphaned":        "Its folder is gone already.",
	"invalid_install": "Its files stay untouched.",
}

// Opens the skills you installed from the hub, each with its update status once that is checked, enter opening its page. Then the install
// records with no matching skill, each removed with enter after a question. Then updating them all, over your changes or not, and scanning
// them again
func (s *screen) updates() tea.Cmd {
	t := s.kit.Env.Theme
	var (
		// Every hub install record as last checked, and each record keyed by its skill name
		records  []*skillsv1.UpdateCheck
		recordOf map[string]*skillsv1.UpdateCheck
		loaded   bool
		list     *cards.List
		// Checks asked for and checks shown. Only the latest check asked for is shown
		asked, answers int
	)
	// Install records with no matching skill among the skills shown, like a record left after its folder was deleted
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
	// Update status of the skills, checked again each time the page gets focus after an update ran, since an update may have run from a
	// skill page opened here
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
				// A note shown since, like an update result, stays on screen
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
	// An update leaves the skills other than they were checked, so they are read and checked again
	again := func() tea.Cmd {
		loaded = false
		return tea.Batch(s.reload(), check())
	}
	acts := []*act{
		{title: "Update every skill", about: "Gets the newest version of each skill, except the skills you changed.", verb: "update",
			run: func(*cards.List) tea.Cmd { return s.update("", false, again) }},
		{title: "Update over your changes", about: "Gets the newest version of each skill, replacing changes you made.", verb: "update",
			run: func(*cards.List) tea.Cmd { return s.update("", true, again) }},
		{title: "Scan", about: "Looks for danger in each of these skills again, their Python code too.", verb: "scan",
			run: func(*cards.List) tea.Cmd { return s.audit("") }},
	}
	var shown []*skillsv1.Skill
	var gone []*skillsv1.UpdateCheck
	// Cells as last made and the inputs they were made from: the skills reading, the checks shown, whether the latest check asked for was
	// shown, and the theme
	var made struct {
		ok           bool
		gen, answers int
		loaded       bool
		look         theme.ID
		cells        [][]string
	}
	fill := func() [][]string {
		look := s.kit.Env.Theme.ID()
		if made.ok && made.gen == s.gen && made.answers == answers && made.loaded == loaded && made.look == look {
			return made.cells
		}
		shown = s.hubSkills()
		gone = left(shown)
		rows := make([][]string, 0, len(shown)+len(gone)+len(acts))
		for _, skill := range shown {
			state := render.Dim("Checking...", t)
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
		// Until both your skills and their update status are read, the list shows the loading spinner in place of its empty text
		Empty: func() string { return tui.Waiting(loaded && s.loaded, s.err, "No hub skills yet.") },
		Detail: func(i int) []string {
			switch {
			case i < 0:
				return nil
			case i < len(shown):
				return []string{described(shown[i].GetDescription())}
			case i < len(shown)+len(gone):
				return []string{cmp.Or(leftWords[gone[i-len(shown)].GetStatus()], "Its skill is no longer among your skills.")}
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
				if forgetWords[gone[i-len(shown)].GetStatus()] != "" {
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
					if record := gone[i-len(shown)]; forgetWords[record.GetStatus()] != "" {
						return s.forget(l, record.GetName(), forgetWords[record.GetStatus()], again)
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

// Skills installed from the hub, as last read, which the caller only reads
func (s *screen) hubSkills() []*skillsv1.Skill { return s.fromHub }

// A hub skill's update status in words, coloured by what it means
func (s *screen) checkState(status string) string {
	t := s.kit.Env.Theme
	said := cmp.Or(checkWords[status], "Can't be checked")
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

// forgetting is the question asked before the install record of the skill with the name goes, saying what happens to its files
func forgetting(name, files string) cards.Question {
	return cards.Question{Text: "Remove the install record for " + plain(name) + "? " + files, Verb: "Remove"}
}

// Removes a hub install record with no matching skill, after a question that says what happens to its files, then runs then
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
			// The follow-up runs first and sets its busy note, so the done note set after it is the note left showing once the work ends
			next := then()
			return tea.Batch(next, s.hub.Done("Removed the install record for "+name+"."))
		})
	})
	return nil
}
