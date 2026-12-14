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

// Opens the Sources subpage listing custom GitHub skill repositories.
func (s *screen) sources() tea.Cmd {
	t := s.kit.Env.Theme
	var list *cards.List
	list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   "Sources",
		Glyph:   t.Glyphs.Ext,
		Key:     Screen + ":sources",
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro:   func() []string { return []string{"Custom GitHub repositories searched by the skills hub."} },
		Columns: configapp.Columns,
		Rows: func() [][]string {
			cur := s.kit.Env.Theme
			rows := make([][]string, 0, len(s.taps)+1)
			for _, tap := range s.taps {
				rows = append(rows, []string{plain(tap.GetRepo()), "", ""})
			}
			return append(rows, []string{"Add a source", render.Dim(cur.Glyphs.Forward, cur), ""})
		},
		Detail: func(i int) []string {
			if i >= len(s.taps) {
				return []string{"Add a GitHub repository containing skills."}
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

// addSource prompts for a GitHub repo and folder, adds or updates the tap, and selects it.
func (s *screen) addSource(list *cards.List) tea.Cmd {
	f := s.kit.Flow(s.hub, "Add a source")
	repository := cards.Field{ID: "repo", Label: "Repository", Required: true, Check: func(typed string) string {
		if owner, name, ok := strings.Cut(strings.TrimSpace(typed), "/"); !ok || owner == "" || name == "" || strings.Contains(name, "/") {
			return "owner/name"
		}
		return ""
	}, Help: "GitHub repository containing skills."}
	folder := cards.Field{ID: "folder", Label: "Folder", Help: "The repository folder that contains its skills."}
	return f.Ask("", []cards.Field{repository, folder}, "Add", func(values map[string]string) tea.Cmd {
		repo := strings.TrimSpace(values["repo"])
		return tea.Batch(f.End(), s.tap(repo, values["folder"], false, func() {
			list.Select(slices.IndexFunc(s.taps, func(tap *skillsv1.SkillTap) bool { return tap.GetRepo() == repo }))
		}))
	})
}

// sourceDetail formats the sanitized skills folder path for a hub source.
func sourceDetail(tap *skillsv1.SkillTap) string {
	return "Reads skills from the " + cmp.Or(strings.TrimSuffix(plain(tap.GetPath()), "/"), "skills") + " folder."
}

// removingSource builds the confirmation prompt before removing a hub source.
func removingSource(repo string) cards.Question {
	return cards.Question{Text: "Remove " + plain(repo) + "? The hub will stop searching it; installed skills remain.", Verb: "Remove"}
}

// Prompts to remove a custom GitHub source.
func (s *screen) removeSource(l *cards.List, repo string) tea.Cmd {
	l.Confirm(removingSource(repo), func() tea.Cmd { return s.tap(repo, "", true, nil) })
	return nil
}

// tap adds, updates, or removes a GitHub skill source and displays the outcome.
func (s *screen) tap(repo, folder string, remove bool, after func()) tea.Cmd {
	s.hub.Busy("Saving...")
	known := slices.ContainsFunc(s.taps, func(tap *skillsv1.SkillTap) bool { return tap.GetRepo() == repo })
	request := &skillsv1.TapRequest{Scope: s.scope(), Repo: repo, Path: strings.TrimSpace(folder), Remove: remove}
	return tui.Call(s.hub, func() (*skillsv1.TapResponse, error) {
		return s.service.Tap(s.kit.Env.Ctx, request)
	}, func(response *skillsv1.TapResponse) tea.Cmd {
		// Wait to show the result until the refreshed list reflects the change.
		done := func(said string) tea.Cmd { return s.read(func() tea.Cmd { return s.hub.Done(said) }) }
		switch {
		case remove && response.GetChanged():
			return done("Removed " + repo + ".")
		case remove:
			return s.hub.Fail(repo + " is not in your sources.")
		case response.GetChanged() && known:
			s.after = after
			shown := cmp.Or(strings.Trim(strings.TrimSpace(folder), "/"), "skills")
			return done("Updated " + repo + " to read skills from the " + shown + " folder.")
		case response.GetChanged():
			s.after = after
			return done("Added " + repo + " to hub sources.")
		}
		return s.hub.Done(repo + " is already in your sources.")
	})
}
