package app

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// filesPage builds the page for the settings and keys files and reads their state when it opens. The page shows where the files are and
// whether they exist, opens each file in the editor, checks the settings file and counts the keys again after an edit, and copies their
// paths.
func (s *settings) filesPage() (*cards.Hub, tea.Cmd) {
	page := s.on(nil)
	view, reread := page.files()
	page.hub = s.kit.Hub(Settings+filesArea, view)
	return page.hub, reread
}

// files returns the file action list and the command that reads the file locations to fill it.
func (s *settings) files() (*cards.List, tea.Cmd) {
	t := s.kit.Env.Theme
	var files *configv1.FilesResponse
	var acts []action
	var loaded bool
	var failed error
	where := func(path string, exists bool) string {
		if exists || path == "" {
			return path
		}
		return path + " (not created yet)"
	}
	// note says how the files are edited, under the list after what the selected row does
	note := func() string {
		switch {
		case files.GetManagedSystem() != "":
			return render.Dim(files.GetManagedSystem()+" manages this install, so its files are not edited here.", t)
		case files.GetOwn() == "":
			return render.Dim("This profile's settings are stored without a file. Use /settings to edit them.", t)
		}
		return render.Dim("Changes apply the next time icebath reads the setting.", t)
	}
	// facts lists the files' paths. Backups are the dated copies icebath keeps to restore a broken settings file
	facts := func() []render.Fact {
		copies := ""
		if files.GetOwnExists() {
			copies = files.GetBackups()
		}
		return []render.Fact{{Label: "Settings file", Value: where(files.GetOwn(), files.GetOwnExists())}, {Label: "Backups", Value: copies},
			{Label: "Keys file", Value: where(files.GetEnv(), files.GetEnvExists())},
			{Label: "Shared settings", Value: where(files.GetShared(), files.GetSharedExists())}}
	}
	var view *cards.List
	var reread func() tea.Cmd
	reread = func() tea.Cmd {
		return tui.Async(func() func() tea.Cmd {
			response, err := s.service.Files(s.kit.Env.Ctx, &configv1.FilesRequest{Profile: s.named})
			// Whether the keys file is on this machine looks at the disk, so it is found here rather than on the UI loop
			keysHere := err == nil && s.local(response, response.GetEnv())
			return func() tea.Cmd {
				loaded, failed = true, err
				if err == nil {
					files = response
					acts = s.fileActions(files, keysHere)
				}
				view.Refresh()
				if err != nil {
					return s.fail(lang.Reason(err))
				}
				return nil
			}
		})
	}
	view = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   "Settings files",
		Glyph:   t.Glyphs.Settings,
		Key:     "settings:files",
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: []render.Column{{}, {Flex: 1}},
		Rows: func() [][]string {
			rows := make([][]string, len(acts))
			for i, act := range acts {
				rows[i] = []string{act.title, render.Dim(act.about, t)}
			}
			return rows
		},
		Detail: func(i int) []string {
			if view.Shows(1) {
				return []string{note()}
			}
			return render.Blocks([]string{acts[i].about}, []string{note()})
		},
		Facts: func(int) []render.Fact { return facts() },
		Empty: func() string { return tui.Waiting(loaded, failed, "No settings files yet.") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 {
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: acts[i].verb}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use":     func(_ *cards.List, i int) tea.Cmd { return acts[i].run() },
			"hub.refresh": func(*cards.List, int) tea.Cmd { return reread() },
		},
		Free: map[string]bool{"hub.refresh": true},
	})
	view.ToggleDetail()
	return view, reread()
}

// fileActions returns the files page actions for the current files. Unless a package manager manages the install or the profile has no
// settings file, the page offers to edit the settings file, existing or not, and the keys file when it is on this machine. Unless a
// package manager manages the install, it offers to edit the shared settings file. It always offers the check and the path copies.
func (s *settings) fileActions(files *configv1.FilesResponse, keysHere bool) []action {
	var out []action
	own, shared := files.GetOwn(), files.GetShared()
	managed := files.GetManagedSystem() != ""
	if !managed && own != "" {
		out = append(out, action{title: "Settings", about: "Edit and validate this profile's config.yaml", verb: "edit",
			run: func() tea.Cmd { return s.editSettings(files, own, files.GetOwnExists()) }})
		// The page offers the keys file before it exists too, because the first key that a user saves by hand creates the file
		if keysHere {
			out = append(out, action{title: "Keys", about: "Edit the API keys in this profile's .env", verb: "edit",
				run: func() tea.Cmd { return s.editKeys(files.GetEnv()) }})
		}
	}
	if !managed && shared != "" {
		out = append(out, action{title: "Shared settings", about: "Edit and validate the shared config.yaml",
			verb: "edit", run: func() tea.Cmd { return s.editSettings(files, shared, files.GetSharedExists()) }})
	}
	// The check is always offered: it also reports missing keys, and removes stray Remote Config keys without a matching setting
	out = append(out, action{title: "Check", about: "Find errors and missing keys", verb: "check", run: s.check})
	if own != "" {
		out = append(out, action{title: "Settings path", about: "This profile's config.yaml", verb: "copy",
			run: func() tea.Cmd { return s.copy(own, "settings file") }})
	}
	if shared != "" {
		out = append(out, action{title: "Shared settings path", about: "The shared config.yaml", verb: "copy",
			run: func() tea.Cmd { return s.copy(shared, "shared settings file") }})
	}
	return append(out, action{title: "Keys path", about: "This profile's .env", verb: "copy", run: func() tea.Cmd { return s.copy(files.GetEnv(), "keys file") }})
}

// local reports whether the file is on this machine, where the editor runs, rather than on a remote server machine. It checks the disk,
// so it runs off the UI loop.
func (s *settings) local(files *configv1.FilesResponse, path string) bool {
	host, _ := os.Hostname()
	return host == files.GetHost() && fsx.IsDir(filepath.Dir(path))
}

func (s *settings) copy(path, what string) tea.Cmd {
	return tea.Batch(clip.Copy(path), s.hub.Done("Copied the "+what+" path."))
}

// edit runs the editor on the file with the terminal given to the editor, then runs then after the editor exits. The hub shows a note
// while it looks for the editor, and then reports the edit result.
func (s *settings) edit(path string, then func() tea.Cmd) tea.Cmd {
	s.hub.Busy("Opening your editor...")
	return tui.EditFile(s.kit.Env.Ctx, path, func(err error) tea.Cmd {
		if err != nil {
			return s.hub.Fail(unedited(path, err))
		}
		s.hub.Quiet()
		return then()
	})
}

// unedited explains why the file did not open in an editor, and gives the file path when no editor was found so the user can open it.
func unedited(path string, err error) string {
	if errors.Is(err, tui.ErrNoEditor) {
		return "The file was not opened because no editor was found. Set EDITOR, or open " + path + " yourself."
	}
	return lang.Reason(err)
}

// editSettings opens a profile config.yaml, the profile's own file or the shared file, in the editor, then checks it. A missing file is
// first created from the example for its scope. A file on this machine is edited in place, and any other file is edited as a copy that
// the server saves back.
func (s *settings) editSettings(files *configv1.FilesResponse, path string, exists bool) tea.Cmd {
	open := func(made bool) tea.Cmd {
		note := func() tea.Cmd { return nil }
		if made {
			note = func() tea.Cmd { return s.hub.Done("Created " + path + " from the example.") }
		}
		return tui.Async(func() func() tea.Cmd {
			local := s.local(files, path)
			return func() tea.Cmd {
				if local {
					return tea.Batch(note(), s.edit(path, s.check))
				}
				s.hub.Busy("Reading the settings file...")
				return tui.Call(s.hub, func() (*configv1.ReadResponse, error) {
					return s.service.Read(s.kit.Env.Ctx, &configv1.ReadRequest{Path: path, Profile: s.named})
				}, func(read *configv1.ReadResponse) tea.Cmd {
					// A copy of the settings file is edited, saved back when it changed
					s.hub.Busy("Opening your editor...")
					return tea.Batch(note(), tui.EditText(s.kit.Env.Ctx, filepath.Base(path), read.GetText(), func(edited string, err error) tea.Cmd {
						switch {
						case err != nil:
							return s.hub.Fail(unedited(path, err))
						case edited == read.GetText():
							return s.check()
						}
						s.hub.Busy("Saving the settings file...")
						return tui.Call(s.hub, func() (*configv1.WriteResponse, error) {
							return s.service.Write(s.kit.Env.Ctx, &configv1.WriteRequest{Path: path, Text: edited, Profile: s.named})
						}, func(*configv1.WriteResponse) tea.Cmd { return s.check() })
					}))
				})
			}
		})
	}
	if exists {
		return open(false)
	}
	s.hub.Busy("Making the settings file...")
	return tui.Call(s.hub, func() (*configv1.SeedResponse, error) {
		return s.service.Seed(s.kit.Env.Ctx, &configv1.SeedRequest{Path: path, Profile: s.named})
	}, func(seeded *configv1.SeedResponse) tea.Cmd { return open(seeded.GetSeeded()) })
}

// Opens the profile's .env in the editor, then says how many of its variables changed, which icebath reads at their next use. The file is
// read before and after off the UI loop
func (s *settings) editKeys(path string) tea.Cmd {
	s.hub.Busy("Reading the keys file...")
	return tui.Call(s.hub, func() (map[string]string, error) {
		before, err := config.ReadDotenv(path)
		if err != nil {
			return nil, err
		}
		// A missing keys file is created empty with owner-only permissions, so the editor never creates a file that other users can read
		file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, errors.New("The keys file was not created because " + strings.TrimSuffix(err.Error(), ".") + ".")
		}
		return before, file.Close()
	}, func(before map[string]string) tea.Cmd {
		return s.edit(path, func() tea.Cmd {
			s.hub.Busy("Reading the keys file again...")
			return tui.Call(s.hub, func() (map[string]string, error) { return config.ReadDotenv(path) }, func(after map[string]string) tea.Cmd {
				updated := 0
				for name, value := range after {
					if old, ok := before[name]; !ok || old != value {
						updated++
					}
				}
				for name := range before {
					if _, ok := after[name]; !ok {
						updated++
					}
				}
				if updated == 0 {
					return s.hub.Done("No keys changed in the keys file.")
				}
				return s.hub.Done(strs.Count(updated, "key") + " changed in the keys file.")
			})
		})
	})
}

// Checks the settings files and the keys the settings read, the report shown over the hub in the order Settings files gives it: what is
// wrong in the files, or that nothing is, then the keys that are needed and missing, those that are set, and last one line counting the
// others that are not set, followed by their names
func (s *settings) check() tea.Cmd {
	s.hub.Busy("Checking...")
	return tui.Call(s.hub, func() (*configv1.CheckResponse, error) {
		return s.service.Check(s.kit.Env.Ctx, &configv1.CheckRequest{Profile: s.named})
	}, func(report *configv1.CheckResponse) tea.Cmd {
		s.hub.Quiet()
		t := s.kit.Env.Theme
		problems := []string{render.Good("No problems found in the settings files.", t)}
		if found := report.GetDiagnostics(); len(found) > 0 {
			problems = nil
			for _, problem := range found {
				problems = append(problems, render.Warm(problem, t))
			}
			problems = render.Section("Problems", problems, t)
		}
		var missing, set, unset []string
		named := func(variable *configv1.Variable) string {
			line := variable.GetName()
			if about := variable.GetAbout(); about != "" {
				line += render.Dim(" · "+about, t)
			}
			return line
		}
		for _, variable := range report.GetRequired() {
			if variable.GetSet() {
				set = append(set, named(variable))
			} else {
				missing = append(missing, render.Warm(named(variable), t))
			}
		}
		for _, variable := range report.GetOptional() {
			if variable.GetSet() {
				set = append(set, named(variable))
			} else {
				unset = append(unset, variable.GetName())
			}
		}
		var others []string
		if len(unset) > 0 {
			verb := " are not set."
			if len(unset) == 1 {
				verb = " is not set."
			}
			others = []string{strs.Count(len(unset), "other key") + verb, render.Dim(strings.Join(unset, ", "), t)}
		}
		lines := render.Blocks(problems, render.Section("Missing keys", missing, t), render.Section("Keys set", set, t), others)
		spec := cards.PageSpec{Title: "Check", Key: "settings:check", Lines: func(int) []string { return lines }}
		// The report removes stray Remote Config keys without a matching setting directly, because those keys have no file to edit
		if strays := report.GetStrays(); len(strays) > 0 {
			spec.Context = cards.HubContext
			spec.Hints = func(*cards.Page) []wm.Hint { return []wm.Hint{{Action: "hub.use", Label: "remove"}} }
			spec.Actions = map[string]func(*cards.Page) tea.Cmd{"hub.use": func(page *cards.Page) tea.Cmd {
				page.Confirm(cards.Question{Text: "Remove " + strs.And(strays) + " from the remote settings?", Verb: "Remove", Deletes: true},
					func() tea.Cmd { return s.unsetStrays(page, strays) })
				return nil
			}}
		}
		return s.hub.Push(cards.NewPage(s.kit.Env, spec))
	})
}

// unsetStrays removes the stray keys from the profile's remote settings, then checks the settings again.
func (s *settings) unsetStrays(page *cards.Page, strays []string) tea.Cmd {
	s.hub.Busy("Removing...")
	return tui.Call(s.hub, func() (struct{}, error) {
		for _, key := range strays {
			if _, err := s.service.Unset(s.kit.Env.Ctx, &configv1.UnsetRequest{Key: key, Profile: s.named}); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, nil
	}, func(struct{}) tea.Cmd { return tea.Batch(s.hub.Close(page), s.check()) })
}
