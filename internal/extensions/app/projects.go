package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	projectplaces "github.com/nickheyer/icebath/v2/internal/extensions/places"
	extensionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Heading of the extensions of the project the window works in, and of those of other projects the person said something of
const (
	projectGroup = "This project"
	agreedGroup  = "Other projects"
	refusedGroup = "Left out"
)

// A row of the page of the extensions of projects: one of the project the window works in, one of another project, or a folder left out
type placeRow struct {
	extension *extensionsv1.ProjectExtension
	here      bool
	refused   *extensionsv1.ProjectRefused
}

// The extensions of the project the window works in, each with how it stands and what it may do, allowed, turned on or off and forgotten in
// place, its settings changed; what the person said of those of other projects, forgotten in place; and the folders left out with why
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
				loaded, failed, response = true, err, got
				rows = nil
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
		Title:   "Extensions of projects",
		Glyph:   s.kit.Env.Theme.Glyphs.Ext,
		Key:     Screen + ".projects",
		Context: cards.HubContext,
		Shared:  []string{extensionsContext},
		Primary: "hub.use",
		Intro: func() []string {
			lines := []string{"A project may keep extensions in its folder " + projectplaces.Holder + ". Each runs in the sessions working in that " +
				"project alone, once you allow it, and asks again whenever its files change."}
			if response != nil && !response.GetOn() {
				lines = append(lines, render.Warm("Project extensions is off in the settings of the extensions, so none loads.", s.kit.Env.Theme))
			}
			if root := response.GetRoot(); root != "" {
				lines = append(lines, render.Dim("This window works in the project at "+root+".", s.kit.Env.Theme))
			}
			return lines
		},
		Columns: configapp.Columns,
		Rows: func() [][]string {
			t := s.kit.Env.Theme
			cells := make([][]string, len(rows))
			for i, r := range rows {
				if r.refused != nil {
					cells[i] = []string{r.refused.GetDir(), "", render.Bad("Left out", t)}
					continue
				}
				cells[i] = []string{strs.Filled(r.extension.GetTitle(), r.extension.GetName()), render.Dim(r.extension.GetVersion(), t),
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
				return []string{r.GetDir(), strs.Full(r.GetWhy())}
			}
			e := rows[i].extension
			lines := []string{e.GetDir()}
			if why := e.GetWhy(); why != "" {
				lines = append(lines, strs.Full(why))
			}
			if d := e.GetDescription(); d != "" {
				lines = append(lines, strs.Full(d))
			}
			lines = append(lines, e.GetReview()...)
			for _, setting := range e.GetSettings() {
				lines = append(lines, setting.GetTitle()+": "+setting.GetValue())
			}
			return lines
		},
		Empty: func() string {
			return tui.Waiting(loaded, failed, "Neither this project nor any other keeps an extension you were asked of.")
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
				hints = append(hints, wm.Hint{Action: "extensions.toggle", Label: "turn off"})
			case e.GetState() == "off":
				hints = append(hints, wm.Hint{Action: "extensions.toggle", Label: "turn on"})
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
				return act("Turning "+e.GetName()+" "+word+"…", e.GetName()+" is "+word+" in its project.", func() error {
					_, err := s.service.TurnProject(s.kit.Env.Ctx, &extensionsv1.TurnProjectRequest{Profile: s.profile, Dir: e.GetDir(), On: on})
					return err
				})
			},
			"hub.remove": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(rows) || rows[i].refused != nil {
					return nil
				}
				e := rows[i].extension
				return act("Forgetting "+e.GetName()+"…", "Forgot what you said of "+e.GetName()+". A session working in its project asks again.",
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

// Word of how an extension of a project stands, in the color of what it calls for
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

// Shows what an extension of the project may do, as an install shows it, and allows it once the person says so
func (s *extensions) allowPlace(folder string, e *extensionsv1.ProjectExtension, reload func() tea.Cmd) tea.Cmd {
	f := s.kit.Flow(s.hub, "Allow "+strs.Filled(e.GetTitle(), e.GetName()))
	choices := []tui.Choice{
		{ID: "allow", Title: "Allow it in this project", Detail: "For its files as they are; it asks again once they change", Verb: "Allow"},
		{ID: "off", Title: "Keep it off", Detail: "It stays off until you turn it on here", Verb: "Keep off"},
	}
	question := strings.Join(append([]string{"The project at " + e.GetRoot() + " keeps this extension."}, e.GetReview()...), "\n")
	return f.PickVerb(question, choices, "off", "Allow", func(choice tui.Choice) tea.Cmd {
		on := choice.ID == "allow"
		s.hub.Busy("Saving your word…")
		return tui.Call(s.hub, func() (*extensionsv1.ProjectExtensionResponse, error) {
			return s.service.AllowProject(s.kit.Env.Ctx, &extensionsv1.ProjectExtensionRequest{Profile: s.profile, Folder: folder, Dir: e.GetDir(),
				On: on})
		}, func(*extensionsv1.ProjectExtensionResponse) tea.Cmd {
			told := e.GetName() + " stays off in its project."
			if on {
				told = e.GetName() + " runs in the sessions of its project from their next reply."
			}
			return tea.Batch(f.End(), s.hub.Done(told), reload())
		})
	})
}

// Asks the settings of an extension of the project, each with what it holds, and keeps those changed with what the person said of it
func (s *extensions) placeSettings(folder string, e *extensionsv1.ProjectExtension, reload func() tea.Cmd) tea.Cmd {
	f := s.kit.Flow(s.hub, "Settings of "+strs.Filled(e.GetTitle(), e.GetName()))
	var fields []cards.Field
	for _, setting := range e.GetSettings() {
		value := ""
		if setting.GetKept() {
			value = setting.GetTyped()
		}
		fields = append(fields, cards.Field{ID: setting.GetKey(), Label: setting.GetTitle(), Value: value, Placeholder: setting.GetTyped(),
			Help: setting.GetAbout()})
	}
	return f.Ask("Kept with what you said of the extension, not in your settings. Leave one empty for its default.", fields, "Save",
		func(values map[string]string) tea.Cmd {
			s.hub.Busy("Saving the settings…")
			return tui.Call(s.hub, func() (struct{}, error) {
				for _, setting := range e.GetSettings() {
					typed := strings.TrimSpace(values[setting.GetKey()])
					// One left as it was, or left empty while its default stands, is not written again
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
				return tea.Batch(f.End(), s.hub.Done("Saved the settings of "+e.GetName()+"."), reload())
			})
		})
}
