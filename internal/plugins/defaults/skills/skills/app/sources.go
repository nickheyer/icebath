package app

import (
	"cmp"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	skillsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Opens the sources: GitHub repositories the skill hub searches besides its registries, each removed with enter after the question, and the
// row that adds a source
func (s *screen) sources() tea.Cmd {
	t := s.kit.Env.Theme
	var list *cards.List
	list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   "Sources",
		Glyph:   t.Glyphs.Ext,
		Key:     Screen + ":sources",
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro:   func() []string { return []string{"GitHub repositories the skill hub searches besides its registries."} },
		Columns: configapp.Columns,
		Rows: func() [][]string {
			rows := make([][]string, 0, len(s.taps)+1)
			for _, tap := range s.taps {
				rows = append(rows, []string{plain(tap.GetRepo()), "", ""})
			}
			return append(rows, []string{"Add a source", render.Dim(t.Glyphs.Forward, t), ""})
		},
		Detail: func(i int) []string {
			if i >= len(s.taps) {
				return []string{"A GitHub repository that holds skills."}
			}
			return []string{sourceDetail(s.taps[i])}
		},
		Free: map[string]bool{"hub.add": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch {
			case i < 0:
				return []wm.Hint{{Action: "hub.add", Label: "add"}}
			case i >= len(s.taps):
				return []wm.Hint{{Action: "hub.use", Label: "add"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "remove"}, {Action: "hub.add", Label: "add"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				if i >= len(s.taps) {
					return s.addSource(l)
				}
				return s.removeSource(l, s.taps[i].GetRepo())
			},
			"hub.add": func(l *cards.List, _ int) tea.Cmd { return s.addSource(l) },
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i >= len(s.taps) {
					return nil
				}
				return s.removeSource(l, s.taps[i].GetRepo())
			},
		},
	})
	list.ToggleDetail()
	s.views.Add(list)
	return s.hub.Push(list)
}

// addSource asks for the repository and the skills folder for a new source, then adds the source and selects it on the list. When the
// repository is a source already, it takes the new folder
func (s *screen) addSource(list *cards.List) tea.Cmd {
	f := s.kit.Flow(s.hub, "Add a source")
	repository := cards.Field{ID: "repo", Label: "Repository", Required: true, Check: func(typed string) string {
		if owner, name, ok := strings.Cut(strings.TrimSpace(typed), "/"); !ok || owner == "" || name == "" || strings.Contains(name, "/") {
			return "owner/name"
		}
		return ""
	}, Help: "A GitHub repository of skills."}
	folder := cards.Field{ID: "folder", Label: "Folder", Help: "The repository folder that contains its skills."}
	return f.Ask("", []cards.Field{repository, folder}, "Add", func(values map[string]string) tea.Cmd {
		repo := strings.TrimSpace(values["repo"])
		return tea.Batch(f.End(), s.tap(repo, values["folder"], false, func() {
			list.Select(slices.IndexFunc(s.taps, func(tap *skillsv1.SkillTap) bool { return tap.GetRepo() == repo }))
		}))
	})
}

// sourceDetail says which folder of a source holds its skills, safe to draw
func sourceDetail(tap *skillsv1.SkillTap) string {
	return "Its skills are in its " + cmp.Or(strings.TrimSuffix(plain(tap.GetPath()), "/"), "skills") + " folder."
}

// removingSource is the question asked before the source repository goes
func removingSource(repo string) cards.Question {
	return cards.Question{Text: "Remove " + plain(repo) + "? The skill hub stops searching it, and skills installed from it stay.", Verb: "Remove"}
}

// Removes a source after the question
func (s *screen) removeSource(l *cards.List, repo string) tea.Cmd {
	l.Confirm(removingSource(repo), func() tea.Cmd { return s.tap(repo, "", true, nil) })
	return nil
}

// tap adds a source with its skills folder, sets the folder on an existing source, or removes the source, and shows a note with the
// result. After an add or folder change, after runs when the sources are read again
func (s *screen) tap(repo, folder string, remove bool, after func()) tea.Cmd {
	s.hub.Busy("Saving...")
	known := slices.ContainsFunc(s.taps, func(tap *skillsv1.SkillTap) bool { return tap.GetRepo() == repo })
	request := &skillsv1.TapRequest{Scope: s.scope(), Repo: repo, Path: strings.TrimSpace(folder), Remove: remove}
	return tui.Call(s.hub, func() (*skillsv1.TapResponse, error) {
		return s.service.Tap(s.kit.Env.Ctx, request)
	}, func(response *skillsv1.TapResponse) tea.Cmd {
		// The note about the result appears once the sources are read again and the list shows the change. The busy note stays until then
		done := func(said string) tea.Cmd { return s.read(func() tea.Cmd { return s.hub.Done(said) }) }
		switch {
		case remove && response.GetChanged():
			return done("Removed " + repo + ".")
		case remove:
			return s.hub.Fail(repo + " is not one of your sources.")
		case response.GetChanged() && known:
			s.after = after
			shown := cmp.Or(strings.Trim(strings.TrimSpace(folder), "/"), "skills")
			return done("The skill hub now reads skills in " + repo + " from the " + shown + " folder.")
		case response.GetChanged():
			s.after = after
			return done("Added " + repo + ". The skill hub searches it now.")
		}
		return s.hub.Done(repo + " is one of your sources already.")
	})
}
