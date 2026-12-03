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
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Page of the files the settings and keys are kept in, read as it opens: where they are and whether they exist, each opened in the editor,
// the settings file checked after an edit and the keys counted again, and their paths copied
func (s *settings) filesPage() (*cards.Hub, tea.Cmd) {
	page := s.on(nil)
	view, reread := page.files()
	page.hub = s.kit.Hub(Settings+filesArea, view)
	return page.hub, reread
}

// List of what can be done with the files, and the reading of where they are that fills it
func (s *settings) files() (*cards.List, tea.Cmd) {
	t := s.kit.Env.Theme
	var files *configv1.FilesResponse
	var acts []action
	var loaded bool
	var failed error
	where := func(path string, exists bool) string {
		if exists {
			return path
		}
		return path + " (not made yet)"
	}
	detail := func() []string {
		var lines []string
		if own := files.GetOwn(); own != "" {
			lines = append(lines, "Settings file: "+where(own, files.GetOwnExists()))
		}
		// The dated copies icebath keeps of the settings file, which a broken one is put back from
		if copies := files.GetBackups(); copies != "" && files.GetOwnExists() {
			lines = append(lines, "Copies of it: "+copies)
		}
		lines = append(lines, "Keys file: "+where(files.GetEnv(), files.GetEnvExists()))
		if shared := files.GetShared(); shared != "" {
			lines = append(lines, "Shared settings file: "+where(shared, files.GetSharedExists()))
		}
		switch {
		case files.GetManagedSystem() != "":
			lines = append(lines, render.Dim(files.GetManagedSystem()+" manages this install, so its files are not edited here.", t))
		case files.GetOwn() == "":
			lines = append(lines, render.Dim("This profile keeps its settings in a store that has no file, so there is nothing to edit by hand.", t))
		default:
			lines = append(lines, render.Dim("icebath reads a change you make by hand the next time it needs the setting.", t))
		}
		return lines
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
					return s.fail(tui.Reason(err))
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
		Intro:   func() []string { return []string{"Open the settings files and your keys file in an editor"} },
		Columns: []render.Column{{}, {Flex: 1, Whole: true}},
		Rows: func() [][]string {
			rows := make([][]string, len(acts))
			for i, act := range acts {
				rows[i] = []string{act.title, render.Dim(act.about, t)}
			}
			return rows
		},
		Detail: func(i int) []string {
			if view.Shows(1) {
				return detail()
			}
			return append([]string{acts[i].about, ""}, detail()...)
		},
		Empty: func() string { return tui.Waiting(loaded, failed, "Nothing to do with the files of this profile.") },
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

// What the files page offers for the files as they are: editing the settings file and the keys file, there yet or not, unless a package
// manager keeps them or the profile keeps no file, editing the settings file every profile shares unless a package manager keeps it,
// checking the settings files once one is there, and copying the paths
func (s *settings) fileActions(files *configv1.FilesResponse, keysHere bool) []action {
	var out []action
	own, shared := files.GetOwn(), files.GetShared()
	managed := files.GetManagedSystem() != ""
	if !managed && own != "" {
		out = append(out, action{title: "Settings", about: "config.yaml of this profile, checked once you close your editor", verb: "edit",
			run: func() tea.Cmd { return s.editSettings(files, own, files.GetOwnExists()) }})
		// Offered before the file is there too: the first key a person keeps by hand makes it
		if keysHere {
			out = append(out, action{title: "Keys", about: ".env, where your API keys are kept", verb: "edit",
				run: func() tea.Cmd { return s.editKeys(files.GetEnv()) }})
		}
	}
	if !managed && shared != "" {
		out = append(out, action{title: "Shared settings", about: "The config.yaml every profile shares, checked once you close your editor",
			verb: "edit", run: func() tea.Cmd { return s.editSettings(files, shared, files.GetSharedExists()) }})
	}
	// Offered whatever files are there: it says which keys are missing too, and takes away the keys of no setting Remote Config holds
	out = append(out, action{title: "Check", about: "Mistakes in the settings files, and keys that are missing", verb: "check", run: s.check})
	if own != "" {
		out = append(out, action{title: "Settings path", about: "Where config.yaml of this profile is", verb: "copy",
			run: func() tea.Cmd { return s.copy(own, "settings file") }})
	}
	if shared != "" {
		out = append(out, action{title: "Shared settings path", about: "Where the config.yaml every profile shares is", verb: "copy",
			run: func() tea.Cmd { return s.copy(shared, "shared settings file") }})
	}
	return append(out, action{title: "Keys path", about: "Where .env is", verb: "copy", run: func() tea.Cmd { return s.copy(files.GetEnv(), "keys file") }})
}

// Whether the file is on this machine, where the editor runs, rather than on the machine of a server the app reaches. It looks at the disk,
// so it runs off the UI loop
func (s *settings) local(files *configv1.FilesResponse, path string) bool {
	host, _ := os.Hostname()
	return host == files.GetHost() && fsx.IsDir(filepath.Dir(path))
}

func (s *settings) copy(path, what string) tea.Cmd {
	return tea.Batch(clip.Copy(path), s.hub.Done("Copied the path of the "+what+"."))
}

// Runs the editor on the file with the terminal handed over to it, then runs then once it is back. The hub says the editor is being
// opened while it is looked for, and what then does says what came of the edit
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

// Why the file was not opened in an editor, where it is when none was found so the person can open it themselves
func unedited(path string, err error) string {
	if errors.Is(err, tui.ErrNoEditor) {
		return "No editor was found. Set EDITOR, or open the file yourself: " + path
	}
	return tui.Reason(err)
}

// Opens a config.yaml of the profile, its own or the one every profile shares, in the editor, made first from the example of its scope when
// it is not there, then checks it: in place on this machine, else a copy saved back through the server
func (s *settings) editSettings(files *configv1.FilesResponse, path string, exists bool) tea.Cmd {
	open := func(made bool) tea.Cmd {
		note := func() tea.Cmd { return nil }
		if made {
			note = func() tea.Cmd { return s.hub.Done("Made " + path + " from the example.") }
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
		// A keys file that is not there yet is made empty and readable by its owner alone, so the editor does not make one others can read
		file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, errors.New("Could not make the keys file. " + strs.Capital(strings.TrimSuffix(err.Error(), ".")) + ".")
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
					return s.hub.Done("Read the keys file again. Nothing in it changed.")
				}
				return s.hub.Done("Read the keys file again. " + strs.Count(updated, "key") + " changed.")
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
		var lines []string
		part := func(heading string, body []string) {
			if len(body) == 0 {
				return
			}
			lines = append(append(lines, "", render.Heading(heading, t)), body...)
		}
		if problems := report.GetDiagnostics(); len(problems) > 0 {
			lines = append(lines, render.Heading("Problems", t))
			for _, problem := range problems {
				lines = append(lines, render.Warm("  "+problem, t))
			}
		} else {
			lines = append(lines, render.Good("No problems found in the settings files.", t))
		}
		var missing, set, unset []string
		named := func(variable *configv1.Variable) string {
			line := "  " + variable.GetName()
			if about := variable.GetAbout(); about != "" {
				line += render.Dim("  "+about, t)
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
		part("Missing keys", missing)
		part("Keys set", set)
		if len(unset) > 0 {
			verb := " are not set."
			if len(unset) == 1 {
				verb = " is not set."
			}
			lines = append(lines, "", strs.Count(len(unset), "other key")+verb, render.Dim(strings.Join(unset, ", "), t))
		}
		// Wrapped once for each width the page is drawn at, not again on every view
		var wrapped []string
		width := -1
		spec := cards.PageSpec{Title: "Check", Key: "settings:check", Fitted: true,
			Lines: func(w int) []string {
				if w != width {
					width, wrapped = w, nil
					for _, line := range lines {
						wrapped = append(wrapped, strings.Split(render.Wrap(line, max(w, 8)), "\n")...)
					}
				}
				return wrapped
			}}
		// Keys of no setting Remote Config holds have no file to take them out of, so the report takes them away itself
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

// Takes the keys of no setting out of the remote settings of the profile, then checks the settings again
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
