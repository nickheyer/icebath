package app

import (
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// trusted opens the trusted projects list. Each trusted folder has its own skills, and enter stops trusting the folder after a question.
// One row asks for a folder to trust, and another row trusts the session project while that project is not trusted
func (s *screen) trusted() tea.Cmd {
	t := s.kit.Env.Theme
	folders := func() []string { return s.state.GetTrusted() }
	var list *cards.List
	list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   "Trusted projects",
		Glyph:   t.Glyphs.Ext,
		Key:     Screen + ":trusted",
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			return []string{"Project folders with skills that load for sessions working in them."}
		},
		Columns: configapp.Columns,
		Rows: func() [][]string {
			rows := make([][]string, 0, len(folders())+2)
			for _, folder := range folders() {
				rows = append(rows, []string{plain(folder), "", ""})
			}
			rows = append(rows, []string{"Add a folder", render.Dim(t.Glyphs.Forward, t), ""})
			if a := s.trustThis(); a != nil {
				rows = append(rows, []string{a.title, "", ""})
			}
			return rows
		},
		Detail: func(i int) []string {
			switch n := len(folders()); {
			case i < n:
				return []string{"Its skills load from its " + strs.And(skills.ProjectSkillDirs()) + " folders."}
			case i == n:
				return []string{"One of your project folders, such as ~/code/project."}
			}
			if a := s.trustThis(); a != nil {
				return []string{a.about}
			}
			return nil
		},
		Free: map[string]bool{"hub.add": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch n := len(folders()); {
			case i < 0:
				return []wm.Hint{{Action: "hub.add", Label: "add"}}
			case i < n:
				return []wm.Hint{{Action: "hub.use", Label: "stop trusting"}, {Action: "hub.add", Label: "add"}}
			case i == n:
				return []wm.Hint{{Action: "hub.use", Label: "add"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "trust"}, {Action: "hub.add", Label: "add"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				switch n := len(folders()); {
				case i < n:
					return s.untrust(l, folders()[i])
				case i == n:
					return s.addFolder(l)
				}
				if a := s.trustThis(); a != nil {
					return a.run(l)
				}
				return nil
			},
			"hub.add": func(l *cards.List, _ int) tea.Cmd { return s.addFolder(l) },
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i < len(folders()) {
					return s.untrust(l, folders()[i])
				}
				return nil
			},
		},
	})
	list.ToggleDetail()
	s.views.Add(list)
	return s.hub.Push(list)
}

// addFolder asks for a project folder to trust, with tab completion, then trusts the folder and selects it on the list. The server resolves
// the folder on its own computer and against its own home folder, so the selected row is the row that the server added, regardless of the
// resolved path
func (s *screen) addFolder(list *cards.List) tea.Cmd {
	field := cards.Field{Label: "Folder", Path: cards.PathFolder, Check: func(typed string) string {
		// A folder named through a variable, such as ${PROJECTS}/web, is kept as written and found by the server
		if strings.TrimSpace(typed) != "" && !config.Referencing(typed) && !absolute(typed) {
			return "Enter the folder's full path, starting with / or ~, such as ~/code/project."
		}
		return ""
	}}
	return s.kit.Ask(s.hub, "Add a folder", field, "Trust", func(folder string) tea.Cmd {
		before := slices.Clone(s.state.GetTrusted())
		return s.trust(folder, false, func() {
			list.Select(slices.IndexFunc(s.state.GetTrusted(), func(now string) bool { return !slices.Contains(before, now) }))
		})
	})
}

// untrusting is the question asked before the trusted folder stops giving its own skills
func untrusting(folder string) cards.Question {
	return cards.Question{Text: "Stop trusting " + plain(folder) + "? Its own skills no longer load.", Verb: "Stop trusting"}
}

// Stops trusting a folder after the question
func (s *screen) untrust(l *cards.List, folder string) tea.Cmd {
	l.Confirm(untrusting(folder), func() tea.Cmd { return s.trust(folder, true, nil) })
	return nil
}
