package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	extensionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Group headings on the project extensions page.
const (
	projectGroup = "This project"
	agreedGroup  = "Other projects"
	refusedGroup = "Skipped"
)

// placeRow represents a project extension in the current project, an approved extension in another project, or a skipped folder.
type placeRow struct {
	extension *extensionsv1.ProjectExtension
	here      bool
	refused   *extensionsv1.ProjectRefused
}

// projectsPage opens the project extensions screen for managing local project extensions and saved approvals.
func (s *extensions) projectsPage() tea.Cmd {
	folder := s.kit.Env.WorkDir()
	var response *extensionsv1.ProjectsResponse
	var loaded bool
	var failed error
	var rows []placeRow
	var view *cards.List
	reload := func() tea.Cmd {
		ctx := s.kit.Env.Ctx
		return tui.Async(func() func() tea.Cmd {
			got, err := s.service.Projects(ctx, &extensionsv1.ProjectsRequest{Profile: s.profile, Folder: folder})
			return func() tea.Cmd {
				loaded, failed = true, err
				if err != nil {
					view.Refresh()
					return s.hub.Fail(lang.Reason(err))
				}
				response, rows = got, nil
				for _, e := range got.GetExtensions() {
					rows = append(rows, placeRow{extension: e, here: true})
				}
				for _, e := range got.GetAgreed() {
					rows = append(rows, placeRow{extension: e})
				}
				for _, r := range got.GetRefused() {
					rows = append(rows, placeRow{refused: r})
				}
				view.Refresh()
				return nil
			}
		})
	}
	act := func(busy, done string, call func() error) tea.Cmd {
		s.hub.Busy(busy)
		return tui.Call(s.hub, func() (struct{}, error) { return struct{}{}, call() }, func(struct{}) tea.Cmd {
			return tea.Batch(s.hub.Done(done), reload())
		})
	}
	view = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   "Project extensions",
		Glyph:   s.kit.Env.Theme.Glyphs.Ext,
		Key:     Screen + ".projects",
		Context: cards.HubContext,
		Shared:  []string{extensionsContext},
		Primary: "hub.use",
		// Show the project root in the frame status bar so resolving it does not shift rows.
		Status:  func() string { return response.GetRoot() },
		Columns: configapp.Columns,
		Rows: func() [][]string {
			t := s.kit.Env.Theme
			cells := make([][]string, len(rows))
			for i, r := range rows {
				if r.refused != nil {
					cells[i] = []string{r.refused.GetDir(), "", render.Bad("Skipped", t)}
					continue
				}
				cells[i] = []string{strs.Filled(r.extension.GetTitle(), r.extension.GetName()), "",
					placeWord(r.extension, t)}
			}
			return cells
		},
		Group: func(i int) string {
			switch {
			case i < 0 || i >= len(rows):
				return ""
			case rows[i].refused != nil:
				return refusedGroup
			case rows[i].here:
				return projectGroup
			}
			return agreedGroup
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(rows) {
				return nil
			}
			if r := rows[i].refused; r != nil {
				return []string{strs.Full(r.GetWhy())}
			}
			e := rows[i].extension
			var lines []string
			if why := e.GetWhy(); why != "" {
				lines = append(lines, strs.Full(why))
			}
			if d := e.GetDescription(); d != "" {
				lines = append(lines, strs.Full(d))
			}
			return append(lines, e.GetReview()...)
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(rows) {
				return nil
			}
			if r := rows[i].refused; r != nil {
				return []render.Fact{{Label: "Folder", Value: r.GetDir()}}
			}
			e := rows[i].extension
			facts := []render.Fact{{Label: "Folder", Value: e.GetDir()}}
			for _, setting := range e.GetSettings() {
				facts = append(facts, render.Fact{Label: setting.GetTitle(), Value: setting.GetValue()})
			}
			return facts
		},
		Empty: func() string {
			return tui.Waiting(loaded, failed, "No project extensions yet.")
		},
		Free: map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(rows) || rows[i].refused != nil {
				return nil
			}
			e := rows[i].extension
			var hints []wm.Hint
			switch {
			case rows[i].here && (e.GetState() == "waiting" || e.GetState() == "changed"):
				hints = append(hints, wm.Hint{Action: "hub.use", Label: "allow"})
			case e.GetState() == "on":
				hints = append(hints, wm.Hint{Action: "extensions.toggle", Label: "disable"})
			case e.GetState() == "off":
				hints = append(hints, wm.Hint{Action: "extensions.toggle", Label: "enable"})
			}
			if rows[i].here && len(e.GetSettings()) > 0 {
				hints = append(hints, wm.Hint{Action: "hub.use", Label: "settings"})
			}
			return append(hints, wm.Hint{Action: "hub.remove", Label: "forget"})
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(rows) || rows[i].refused != nil || !rows[i].here {
					return nil
				}
				e := rows[i].extension
				if e.GetState() == "waiting" || e.GetState() == "changed" {
					return s.allowPlace(folder, e, reload)
				}
				if len(e.GetSettings()) > 0 {
					return s.placeSettings(folder, e, reload)
				}
				return nil
			},
			"extensions.toggle": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(rows) || rows[i].refused != nil {
					return nil
				}
				e := rows[i].extension
				on := e.GetState() == "off"
				if e.GetState() != "on" && e.GetState() != "off" {
					return nil
				}
				word := "off"
				busy := "Disabling "
				if on {
					word = "on"
					busy = "Enabling "
				}
				return act(busy+e.GetName()+"...", "Updated "+e.GetName()+" ("+word+") in project.", func() error {
					_, err := s.service.TurnProject(s.kit.Env.Ctx, &extensionsv1.TurnProjectRequest{Profile: s.profile, Dir: e.GetDir(), On: on})
					return err
				})
			},
			"hub.remove": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(rows) || rows[i].refused != nil {
					return nil
				}
				e := rows[i].extension
				return act("Forgetting "+e.GetName()+"...", "Forgot approval for "+e.GetName()+"; sessions in this project will prompt again.",
					func() error {
						_, err := s.service.ForgetProject(s.kit.Env.Ctx, &extensionsv1.ProjectExtensionRequest{Profile: s.profile, Folder: folder,
							Dir: e.GetDir()})
						return err
					})
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return reload() },
		},
	})
	expanded := view.ToggleDetail()
	return tea.Batch(expanded, s.hub.Push(view), reload())
}

// placeWord formats the project extension state label in its corresponding color.
func placeWord(e *extensionsv1.ProjectExtension, t theme.Theme) string {
	switch e.GetState() {
	case "on":
		if e.GetRunning() {
			return render.Good("Running", t)
		}
		return render.Good("On", t)
	case "off":
		return render.Dim("Off", t)
	case "waiting":
		return render.Warm("Needs approval", t)
	case "changed":
		return render.Warm("Changed", t)
	}
	return render.Bad("Broken", t)
}

// allowPlace presents project extension permissions and records the user's allow/disable decision.
func (s *extensions) allowPlace(folder string, e *extensionsv1.ProjectExtension, reload func() tea.Cmd) tea.Cmd {
	f := s.kit.Flow(s.hub, "Allow "+strs.Filled(e.GetTitle(), e.GetName()))
	choices := []tui.Choice{
		{ID: "allow", Title: "Allow", Detail: "Allow for current files; prompts again if files change", Verb: "Allow"},
		{ID: "off", Title: "Disable", Detail: "Keep disabled until enabled here", Verb: "Disable"},
	}
	question := strings.Join(append([]string{"Project at " + e.GetRoot() + " contains this extension."}, e.GetReview()...), "\n")
	return f.PickVerb(question, choices, "off", "Allow", func(choice tui.Choice) tea.Cmd {
		on := choice.ID == "allow"
		s.hub.Busy("Saving decision...")
		return tui.Call(s.hub, func() (*extensionsv1.ProjectExtensionResponse, error) {
			return s.service.AllowProject(s.kit.Env.Ctx, &extensionsv1.ProjectExtensionRequest{Profile: s.profile, Folder: folder, Dir: e.GetDir(),
				On: on})
		}, func(*extensionsv1.ProjectExtensionResponse) tea.Cmd {
			told := e.GetName() + " remains disabled in this project."
			if on {
				told = e.GetName() + " enabled in this project (active on next session reply)."
			}
			return tea.Batch(f.End(), s.hub.Done(told), reload())
		})
	})
}

// placeSettings opens a form to edit and persist project extension settings in the agreement record.
func (s *extensions) placeSettings(folder string, e *extensionsv1.ProjectExtension, reload func() tea.Cmd) tea.Cmd {
	f := s.kit.Flow(s.hub, strs.Filled(e.GetTitle(), e.GetName())+" settings")
	var fields []cards.Field
	for _, setting := range e.GetSettings() {
		value := ""
		if setting.GetKept() {
			value = setting.GetTyped()
		}
		fields = append(fields, cards.Field{ID: setting.GetKey(), Label: setting.GetTitle(), Value: value, Help: setting.GetAbout()})
	}
	return f.Ask("Saved with your project extension approval, separate from profile settings.", fields, "Save",
		func(values map[string]string) tea.Cmd {
			s.hub.Busy("Saving settings...")
			return tui.Call(s.hub, func() (struct{}, error) {
				for _, setting := range e.GetSettings() {
					typed := strings.TrimSpace(values[setting.GetKey()])
					// Skip unchanged values and empty inputs for settings still at their default.
					if setting.GetKept() && typed == setting.GetTyped() || !setting.GetKept() && typed == "" {
						continue
					}
					if _, err := s.service.SetProjectSetting(s.kit.Env.Ctx, &extensionsv1.SetProjectSettingRequest{Profile: s.profile,
						Folder: folder, Dir: e.GetDir(), Key: setting.GetKey(), Value: typed}); err != nil {
						return struct{}{}, err
					}
				}
				return struct{}{}, nil
			}, func(struct{}) tea.Cmd {
				return tea.Batch(f.End(), s.hub.Done("Saved settings for "+e.GetName()+"."), reload())
			})
		})
}
