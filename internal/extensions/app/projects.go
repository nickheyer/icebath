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

// Group headings on the project extensions page: the window project, other projects with a user decision, and left-out extension folders
const (
	projectGroup = "This project"
	agreedGroup  = "Other projects"
	refusedGroup = "Left out"
)

// placeRow is a row on the project extensions page: an extension in the window project, an extension in another project, or a
// left-out extension folder
type placeRow struct {
	extension *extensionsv1.ProjectExtension
	here      bool
	refused   *extensionsv1.ProjectRefused
}

// projectsPage opens the project extensions page. It lists the extensions in the window project with their state and what each may do, and
// lets the user allow, enable, disable or forget each extension in place and change its settings. It also lists the user decisions on
// extensions in other projects, which the user can forget in place, and the left-out extension folders with the reason for each folder.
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
		// The window project sits in the frame trailer, so learning the project does not move any row
		Status:  func() string { return response.GetRoot() },
		Columns: configapp.Columns,
		Rows: func() [][]string {
			t := s.kit.Env.Theme
			cells := make([][]string, len(rows))
			for i, r := range rows {
				if r.refused != nil {
					cells[i] = []string{r.refused.GetDir(), "", render.Bad("Left out", t)}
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
				if on {
					word = "on"
				}
				return act("Turning "+e.GetName()+" "+word+"...", "Turned "+e.GetName()+" "+word+" in its project.", func() error {
					_, err := s.service.TurnProject(s.kit.Env.Ctx, &extensionsv1.TurnProjectRequest{Profile: s.profile, Dir: e.GetDir(), On: on})
					return err
				})
			},
			"hub.remove": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(rows) || rows[i].refused != nil {
					return nil
				}
				e := rows[i].extension
				return act("Forgetting "+e.GetName()+"...", "Forgot your decision for "+e.GetName()+", so its project's sessions ask again.",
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

// placeWord returns the state word for a project extension, in a color that matches the state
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
		return render.Warm("Asks you", t)
	case "changed":
		return render.Warm("Changed", t)
	}
	return render.Bad("Broken", t)
}

// allowPlace shows what a project extension may do, the way an install shows it, and then allows the extension or keeps it off by the
// user's choice
func (s *extensions) allowPlace(folder string, e *extensionsv1.ProjectExtension, reload func() tea.Cmd) tea.Cmd {
	f := s.kit.Flow(s.hub, "Allow "+strs.Filled(e.GetTitle(), e.GetName()))
	choices := []tui.Choice{
		{ID: "allow", Title: "Allow it", Detail: "For its current files. It asks again when they change", Verb: "Allow"},
		{ID: "off", Title: "Disable", Detail: "It stays off until you turn it on here", Verb: "Disable"},
	}
	question := strings.Join(append([]string{"The project at " + e.GetRoot() + " contains this extension."}, e.GetReview()...), "\n")
	return f.PickVerb(question, choices, "off", "Allow", func(choice tui.Choice) tea.Cmd {
		on := choice.ID == "allow"
		s.hub.Busy("Saving your decision...")
		return tui.Call(s.hub, func() (*extensionsv1.ProjectExtensionResponse, error) {
			return s.service.AllowProject(s.kit.Env.Ctx, &extensionsv1.ProjectExtensionRequest{Profile: s.profile, Folder: folder, Dir: e.GetDir(),
				On: on})
		}, func(*extensionsv1.ProjectExtensionResponse) tea.Cmd {
			told := e.GetName() + " stays off in its project."
			if on {
				told = e.GetName() + " runs in its project's sessions from their next reply."
			}
			return tea.Batch(f.End(), s.hub.Done(told), reload())
		})
	})
}

// placeSettings asks for the project extension settings, each filled with its stored value if any, and stores every changed value
// with the user decision for the extension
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
	return f.Ask("Stored with your decision for this extension, not in your settings.", fields, "Save",
		func(values map[string]string) tea.Cmd {
			s.hub.Busy("Saving the settings...")
			return tui.Call(s.hub, func() (struct{}, error) {
				for _, setting := range e.GetSettings() {
					typed := strings.TrimSpace(values[setting.GetKey()])
					// The loop skips an unchanged value, and an empty value for a setting that still uses its default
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
				return tea.Batch(f.End(), s.hub.Done("Saved "+e.GetName()+"'s settings."), reload())
			})
		})
}
