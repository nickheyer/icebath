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

// trusted opens the Trusted Projects subpage to add or remove project skill directories.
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
			return []string{"Project directories with local skills loaded for matching sessions."}
		},
		Columns: configapp.Columns,
		Rows: func() [][]string {
			cur := s.kit.Env.Theme
			rows := make([][]string, 0, len(folders())+2)
			for _, folder := range folders() {
				rows = append(rows, []string{plain(folder), "", ""})
			}
			rows = append(rows, []string{"Add a folder", render.Dim(cur.Glyphs.Forward, cur), ""})
			if a := s.trustThis(); a != nil {
				rows = append(rows, []string{a.title, "", ""})
			}
			return rows
		},
		Detail: func(i int) []string {
			switch n := len(folders()); {
			case i < n:
				return []string{"Loads skills from " + strs.And(skills.ProjectSkillDirs()) + "."}
			case i == n:
				return []string{"Add a project directory, such as ~/code/project."}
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

// addFolder prompts for a project directory, trusts it, and selects the newly added entry.
func (s *screen) addFolder(list *cards.List) tea.Cmd {
	field := cards.Field{Label: "Folder", Path: cards.PathFolder, Check: func(typed string) string {
		// Preserve paths referencing environment variables (such as ${PROJECTS}/web) for server-side expansion.
		if strings.TrimSpace(typed) != "" && !config.Referencing(typed) && !absolute(typed) {
			return "Enter a full path starting with / or ~, such as ~/code/project."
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

// untrusting builds the confirmation prompt before untrusting a project directory.
func untrusting(folder string) cards.Question {
	return cards.Question{Text: "Stop trusting " + plain(folder) + "? Its local skills will no longer load.", Verb: "Stop trusting"}
}

// Prompts to untrust a project directory.
func (s *screen) untrust(l *cards.List, folder string) tea.Cmd {
	l.Confirm(untrusting(folder), func() tea.Cmd { return s.trust(folder, true, nil) })
	return nil
}
