package app

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	hub "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/skills/skills"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	skillsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Opens the skills you changed: the built-in ones you edited and those you made, each opening its page, then publishing a folder, saving
// your skills from the hub to a list, installing from one, whether icebath copies its own skills into this profile, and repairing them
func (s *screen) changed() tea.Cmd {
	t := s.kit.Env.Theme
	var shown []*skillsv1.Skill
	var acts []*act
	// Cells as last made, with the reading generation and the theme they were made for. The same cells are returned until either changes
	var made cached
	var list *cards.List
	list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   "Skills you changed",
		Glyph:   t.Glyphs.Ext,
		Key:     Screen + ":changed",
		Context: cards.HubContext,
		Primary: "hub.use",
		// The frame's trailer counts the built-in skills you edited and the skills you made.
		Status:  func() string { return strs.Count(len(s.yours()), "skill") + " changed" },
		Columns: configapp.Columns,
		Rows: func() [][]string {
			if look := s.kit.Env.Theme.ID(); !made.ok || made.gen != s.gen || made.look != look {
				shown, acts = s.yours(), s.keepActs()
				rows := make([][]string, 0, len(shown)+len(acts))
				for _, skill := range shown {
					rows = append(rows, []string{plain(skill.GetName()), "", skillState(skill.GetShown(), t)})
				}
				for _, a := range acts {
					mark := ""
					if a.opens {
						mark = render.Dim(t.Glyphs.Forward, t)
					}
					rows = append(rows, []string{a.title, mark, ""})
				}
				made = cached{ok: true, gen: s.gen, look: look, cells: rows}
			}
			return made.cells
		},
		Group: func(i int) string {
			switch {
			case i >= len(shown):
				return acts[i-len(shown)].group
			case shown[i].GetSource() == "builtin":
				return editedGroup
			}
			return madeGroup
		},
		Detail: func(i int) []string {
			switch {
			case i < 0:
				return nil
			case i < len(shown):
				return []string{described(shown[i].GetDescription())}
			}
			return []string{acts[i-len(shown)].about}
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch {
			case i < 0:
				return nil
			case i < len(shown):
				return []wm.Hint{{Action: "hub.use", Label: "open"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: acts[i-len(shown)].verb}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				if i < len(shown) {
					return s.skillPage(shown[i].GetName())
				}
				return acts[i-len(shown)].run(l)
			},
		},
	})
	list.ToggleDetail()
	s.views.Add(list)
	return s.hub.Push(list)
}

// Headings on the page listing the skills you changed
const (
	editedGroup = "Edited"
	madeGroup   = "Made by you"
	copiesGroup = "Copies"
)

// Actions on the changed skills page besides opening the skills: publishing one of your skill folders, saving and installing a list,
// copying the built-in skills or not and removing the copies you never edited once copying stops, and repairing the official skills
func (s *screen) keepActs() []*act {
	acts := []*act{
		{title: "Publish a folder", about: "Shares one of your skill folders on GitHub or ClawHub, from your skills or anywhere else.", verb: "publish",
			opens: true, run: func(*cards.List) tea.Cmd { return s.publishFolder() }, group: madeGroup},
		{title: "Save the list", about: "Writes your skills from the hub and your sources to a file, to install them elsewhere.", verb: "save", opens: true,
			run: func(*cards.List) tea.Cmd { return s.export() }, group: copiesGroup},
		{title: "Install from a list", about: "Installs every skill a saved list names, and adds its sources.", verb: "install", opens: true,
			run: func(*cards.List) tea.Cmd { return s.importList() }, group: copiesGroup},
	}
	if s.state.GetOptedOut() {
		acts = append(acts, &act{title: "Copy built-in skills again", about: "icebath copies its own skills into this profile again and keeps them up to date.",
			verb: "copy", run: func(*cards.List) tea.Cmd { return s.optOut(false) }, group: copiesGroup},
			&act{title: "Remove unedited copies", about: "Deletes the built-in skills copied into this profile that you never edited. Those you edited stay.",
				verb: "remove", run: func(l *cards.List) tea.Cmd { return s.removePristine(l) }, group: copiesGroup})
	} else {
		acts = append(acts, &act{title: "Stop copying built-in skills", about: "icebath no longer copies its own skills into this profile, nor updates them there.",
			verb: "stop", run: func(l *cards.List) tea.Cmd {
				l.Confirm(cards.Question{Text: "Stop copying icebath's own skills into this profile? The ones copied stay, and no update reaches them.",
					Verb: "Stop copying"}, func() tea.Cmd { return s.optOut(true) })
				return nil
			}, group: copiesGroup})
	}
	return append(acts, &act{title: "Repair official skills", about: "Records this profile's official skills as installed from the skill hub, " +
		"or puts their official copies in place.", verb: "repair", opens: true, run: func(l *cards.List) tea.Cmd { return s.repairOfficial(l) },
		group: copiesGroup})
}

// Deletes the built-in skills copied into the profile that the user never edited, after a question naming them
func (s *screen) removePristine(l *cards.List) tea.Cmd {
	s.hub.Busy("Finding the unedited copies...")
	preview := &skillsv1.OptOutRequest{Scope: s.scope(), Out: true, Dry: true}
	return tui.Call(s.hub, func() (*skillsv1.OptOutResponse, error) {
		return s.service.OptOut(s.kit.Env.Ctx, preview)
	}, func(found *skillsv1.OptOutResponse) tea.Cmd {
		s.hub.Quiet()
		names := found.GetRemoved()
		if len(names) == 0 {
			return s.hub.Done("No unmodified built-in skills remain to remove.")
		}
		l.Confirm(pristine(names), func() tea.Cmd {
			s.hub.Busy("Removing the unedited copies...")
			request := &skillsv1.OptOutRequest{Scope: s.scope(), Out: true, Remove: true}
			return tui.Call(s.hub, func() (*skillsv1.OptOutResponse, error) {
				return s.service.OptOut(s.kit.Env.Ctx, request)
			}, func(removed *skillsv1.OptOutResponse) tea.Cmd {
				return s.read(func() tea.Cmd {
					return s.hub.Done("Removed " + strs.Count(len(removed.GetRemoved()), "built-in skill") + " you never edited.")
				})
			})
		})
		return nil
	})
}

// pristine is the question asked before the built-in skills with the names, which the user never edited, are deleted
func pristine(names []string) cards.Question {
	return cards.Question{Text: "Delete " + strs.Count(len(names), "built-in skill") + " you never edited? " + strs.And(plainAll(names)) + ".",
		Verb: "Delete", Deletes: true}
}

// Repairs the profile's official skills in one of two ways picked on page l: recording the official skills the profile has as installed from
// the skill hub, so hub updates reach them, or putting every official copy in place after a question
func (s *screen) repairOfficial(l *cards.List) tea.Cmd {
	choices := []tui.Choice{
		{ID: "record", Title: "Record them", Detail: "The official skills in this profile count as installed from the skill hub, so its updates reach them",
			Verb: "Record"},
		{ID: "restore", Title: "Restore official copies", Detail: "Installs every official skill as it ships, after a question", Verb: "Restore"},
	}
	intro := []string{"Choose what to do with this profile's official skills."}
	return s.kit.PickFrom(s.hub, "Repair official skills", intro, "repair", choices, "", func(choice tui.Choice) tea.Cmd {
		if choice.ID != "restore" {
			return s.repair("all", false)
		}
		l.Confirm(cards.Question{Text: "Put the official copy of every official skill in place? Those you lack are installed, and copies of them " +
			"you have move to a backup folder first.", Verb: "Restore"}, func() tea.Cmd { return s.repair("all", true) })
		return nil
	})
}

// Repairs one official skill, or all of them: records those the profile holds as installed from the skill hub, and when restoring puts the
// official copy in place first, the user's copies moved to a backup folder
func (s *screen) repair(name string, restore bool) tea.Cmd {
	every := name == "all"
	switch {
	case !restore:
		s.hub.Busy("Looking for official skills...")
	case every:
		s.hub.Busy("Putting the official skills in place...")
	default:
		s.hub.Busy("Restoring " + plain(name) + "...")
	}
	request := &skillsv1.RepairRequest{Scope: s.scope(), Name: name, Restore: restore}
	return tui.Call(s.hub, func() (*skillsv1.RepairResponse, error) {
		return s.service.Repair(s.kit.Env.Ctx, request)
	}, func(response *skillsv1.RepairResponse) tea.Cmd {
		var note string
		switch restored, recorded := response.GetRestored(), response.GetBackfilled(); {
		case restore && !every:
			note = "Put the official copy of " + name + " back."
		case restore && len(restored) > 0:
			note = "Put " + strs.Count(len(restored), "official skill") + " in place: " + strs.And(restored) + "."
		case restore:
			note = "Every official skill is in place already."
		case len(recorded) > 0:
			note = "Recorded " + strs.And(recorded) + " as installed from the skill hub."
		default:
			note = "Every official skill in this profile is recorded already."
		}
		switch backed := len(response.GetBackedUp()); {
		case backed == 1:
			note += " Your copy is kept in " + response.GetBackupDir() + "."
		case backed > 1:
			note += " Your copies are kept in " + response.GetBackupDir() + "."
		}
		return s.read(func() tea.Cmd { return s.hub.Done(note) })
	})
}

// Stops copying the built-in skills into the profile, or copies them again
func (s *screen) optOut(out bool) tea.Cmd {
	if out {
		s.hub.Busy("Saving...")
	} else {
		s.hub.Busy("Copying the built-in skills...")
	}
	request := &skillsv1.OptOutRequest{Scope: s.scope(), Out: out, Sync: !out}
	return tui.Call(s.hub, func() (*skillsv1.OptOutResponse, error) {
		return s.service.OptOut(s.kit.Env.Ctx, request)
	}, func(response *skillsv1.OptOutResponse) tea.Cmd {
		return s.read(func() tea.Cmd { return s.copied(response.GetMessage(), response.GetSynced()) })
	})
}

// Note saying what copying the built-in skills did. When something went wrong or is left for the user to do, the note lists it and stays on
// screen
func (s *screen) copied(message string, synced *skillsv1.Synced) tea.Cmd {
	if problems := synced.GetProblems(); len(problems) > 0 {
		return s.hub.Fail(strings.Join(append([]string{message}, problems...), " "))
	}
	return s.hub.Done(message)
}

// Shows on a page how the profile's copy of a built-in skill differs from the copy icebath ships
func (s *screen) diff(name string) tea.Cmd {
	s.hub.Busy("Comparing " + plain(name) + "...")
	request := &skillsv1.DiffRequest{Scope: s.scope(), Name: name}
	return tui.Call(s.hub, func() (*skillsv1.DiffResponse, error) {
		return s.service.Diff(s.kit.Env.Ctx, request)
	}, func(response *skillsv1.DiffResponse) tea.Cmd {
		s.hub.Quiet()
		files := response.GetFiles()
		if len(files) == 0 {
			return s.hub.Done(name + " matches the copy icebath comes with.")
		}
		return s.drawnPage("Changes to "+name, Screen+":diff", func(w int, t theme.Theme) []string { return diffLines(files, w, t) })
	})
}

// Lines showing how the files in a copy differ, at the given width: a heading per file, then the lines it gained and lost among the lines
// around them, each part led by the copy line it starts at, or a note that the file is only in one copy or is not text. The skill files
// wrote the paths and the diffs, so each is made safe to draw first, and a carriage return in a diff breaks the line
func diffLines(files []*skillsv1.FileDiff, w int, t theme.Theme) []string {
	blocks := [][]string{{"Your copy differs in " + strs.Count(len(files), "file") + "."}}
	for _, file := range files {
		said := []string{render.Heading(plain(file.GetPath()), t)}
		switch file.GetStatus() {
		case "modified":
			// The heading already gives the file name, so the two diff header lines before the first part are left out
			hunks := false
			for _, line := range strings.Split(strings.TrimRight(drawable(file.GetDiff()), "\n"), "\n") {
				line = render.Untab(line)
				switch {
				case strings.HasPrefix(line, "@@"):
					hunks = true
					said = append(said, render.Dim(hunkStart(line), t))
				case !hunks:
				case strings.HasPrefix(line, "+"):
					said = append(said, render.Good(line, t))
				case strings.HasPrefix(line, "-"):
					said = append(said, render.Bad(line, t))
				default:
					said = append(said, line)
				}
			}
		case "added":
			said = append(said, render.Good("Only in your copy.", t))
		case "removed":
			said = append(said, render.Bad("Only in the copy icebath comes with.", t))
		default:
			said = append(said, render.Warm("Not text, so no change is shown.", t))
		}
		blocks = append(blocks, said)
	}
	// The page is fitted, so the lines come wrapped to its width
	return render.Item("", render.Blocks(blocks...), w)
}

// Where a part of a unified diff starts in the user's copy, in words, from its @@ line. The line itself when it can't be read
func hunkStart(line string) string {
	for field := range strings.FieldsSeq(line) {
		if at, ok := strings.CutPrefix(field, "+"); ok {
			at, _, _ = strings.Cut(at, ",")
			if _, err := strconv.Atoi(at); err == nil {
				return "From line " + at
			}
		}
	}
	return line
}

// Problem with a path typed for a file, empty when the path is absolute
func whole(typed string) string {
	if !absolute(typed) {
		return "Enter the file's full path, starting with / or ~, such as ~/skills-list.json."
	}
	return ""
}

// absolute reports whether a typed path is absolute: it starts at the root, the home folder or, on systems with drives, a drive. A ~ for
// another user's home is not absolute, because it is never expanded
func absolute(typed string) bool {
	typed = strings.TrimSpace(typed)
	return strings.HasPrefix(typed, "/") || filepath.IsAbs(fsx.ExpandHome(typed))
}

// Saves the hub skills and the sources to a file on this computer
func (s *screen) export() tea.Cmd {
	field := cards.Field{Label: "File", Path: cards.PathFile, Check: whole,
		Help: "Where to save your skills from the hub and your sources."}
	return s.kit.Ask(s.hub, "Save the list", field, "Save", func(typed string) tea.Cmd {
		s.hub.Busy("Saving the list...")
		request := &skillsv1.ExportRequest{Scope: s.scope()}
		// The list the service wrote and the saved file's full path, made off the UI loop along with the file
		type saved struct {
			response *skillsv1.ExportResponse
			path     string
		}
		return tui.Call(s.hub, func() (saved, error) {
			path := filepath.Clean(fsx.ExpandHome(typed))
			response, err := s.service.Export(s.kit.Env.Ctx, request)
			if err == nil {
				err = fsx.Write(path, []byte(response.GetSnapshot()), 0o644)
			}
			return saved{response: response, path: path}, err
		}, func(done saved) tea.Cmd {
			return s.hub.Done(fmt.Sprintf("Saved %s and %s to %s.", strs.Count(int(done.response.GetSkills()), "skill"),
				strs.Count(int(done.response.GetTaps()), "source"), done.path))
		})
	})
}

// Adds a saved list's sources and installs its skills, showing the progress lines on a page. The page then offers to install anyway the
// skills the scan stopped
func (s *screen) importList() tea.Cmd {
	field := cards.Field{Label: "File", Path: cards.PathFile, Check: whole,
		Help: "A list saved by Save the list."}
	return s.kit.Ask(s.hub, "Install from a list", field, "Install", func(typed string) tea.Cmd {
		scope := s.scope()
		return s.listJob("Installing from a list", func(out tui.Output) (fromList, error) {
			path := filepath.Clean(fsx.ExpandHome(typed))
			out.Status("Reading " + path)
			snap, err := readList(path)
			if err != nil {
				return fromList{}, err
			}
			say := said(out)
			for _, tap := range snap.Taps {
				if tap.Repo != "" {
					if _, err := s.service.Tap(s.kit.Env.Ctx, &skillsv1.TapRequest{Scope: scope, Repo: tap.Repo, Path: tap.Path}); err != nil {
						return fromList{}, err
					}
				}
			}
			if len(snap.Taps) > 0 {
				say(&skillsv1.Line{Text: "Added " + strs.Count(len(snap.Taps), "source") + ".", Tone: skillsv1.Tone_TONE_DIM})
			}
			if len(snap.Skills) == 0 {
				return fromList{empty: true}, nil
			}
			say(&skillsv1.Line{Text: "Installing " + strs.Count(len(snap.Skills), "skill") + " from the list.", Tone: skillsv1.Tone_TONE_HEADING})
			return s.installAll(scope, snap.Skills, false, say)
		})
	})
}

// The saved list of skills at the path, or why it can't be read in words
func readList(path string) (hub.Snapshot, error) {
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return hub.Snapshot{}, errors.New("There is no file at " + path + ".")
	case err != nil:
		return hub.Snapshot{}, err
	}
	snap, err := hub.ReadSnapshot(data)
	if err != nil {
		return hub.Snapshot{}, errors.New(path + " is not a saved list of skills.")
	}
	return snap, nil
}

// Result of installing a list: whether the list was empty, the skills that failed to install, and the subset the scan stopped, which
// installing anyway goes past
type fromList struct {
	empty   bool
	failed  []string
	stopped []hub.SnapshotSkill
}

// Installs a saved list's skills one after another without asking, past what the scan found when forced, and says each progress line when it
// arrives
func (s *screen) installAll(scope *skillsv1.Scope, skills []hub.SnapshotSkill, force bool, say func(*skillsv1.Line)) (fromList, error) {
	var out fromList
	for _, skill := range skills {
		if skill.Identifier == "" {
			say(&skillsv1.Line{Text: "Left out " + cmp.Or(skill.Name, "a skill") + ", which has no identifier.", Tone: skillsv1.Tone_TONE_WARN})
			continue
		}
		label := cmp.Or(skill.Name, skill.Identifier)
		say(&skillsv1.Line{Text: label, Tone: skillsv1.Tone_TONE_HEADING})
		request := &skillsv1.StageRequest{Scope: scope, Identifier: skill.Identifier, Category: skill.Category, Yes: true, Force: force}
		// A skill installed from an address keeps the name given at install time, since its SKILL.md may lack a name
		if skill.Source == "url" {
			request.Name = skill.Name
		}
		final, err := s.stageNow(request, say)
		switch {
		case err != nil && s.kit.Env.Ctx.Err() != nil:
			return out, err
		case err != nil:
			// One that could not be fetched is not installed, and the others are tried all the same
			say(&skillsv1.Line{Text: lang.Reason(err), Tone: skillsv1.Tone_TONE_BAD})
			out.failed = append(out.failed, label)
		case final.GetOutcome() == skillsv1.Outcome_OUTCOME_FAILED:
			out.failed = append(out.failed, label)
			if final.GetForceable() {
				out.stopped = append(out.stopped, skill)
			}
		}
	}
	return out, nil
}

// Stages an install without questions and follows it to its last message, saying each progress line when it arrives
func (s *screen) stageNow(request *skillsv1.StageRequest, say func(*skillsv1.Line)) (*skillsv1.StageResponse, error) {
	stream, err := s.service.Stage(s.kit.Env.Ctx, request)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	return receive(stream.Receive, say)
}

// Installs a list's skills on a job page and reads the skills again once the job ends. The page then offers to install anyway the skills
// the scan stopped
func (s *screen) listJob(title string, run func(out tui.Output) (fromList, error)) tea.Cmd {
	return s.kit.Job(s.hub, title, func(out tui.Output) tui.Outcome {
		result, err := run(out)
		switch {
		case err != nil:
			return tui.Outcome{Err: err}
		case result.empty:
			return tui.Outcome{Note: "The list doesn't contain any skills.", Info: true}
		case len(result.failed) == 0:
			return tui.Outcome{Note: "Every skill on the list is installed."}
		}
		outcome := tui.Outcome{Problems: true, Note: "Not installed: " + strs.And(plainAll(result.failed)) + ". The lines above say why."}
		if stopped := result.stopped; len(stopped) > 0 {
			what, them := "the "+strs.Count(len(stopped), "skill")+" the scan stopped", "them"
			if len(stopped) == 1 {
				what, them = plain(cmp.Or(stopped[0].Name, stopped[0].Identifier)), "it"
			}
			outcome.Next = &tui.Next{Label: "install anyway", Question: &cards.Question{
				Text: "Install " + what + " anyway? The scan found risks in " + them + ", listed above.", Verb: "Install"},
				Run: func() tea.Cmd {
					scope := s.scope()
					return s.listJob("Installing anyway", func(out tui.Output) (fromList, error) { return s.installAll(scope, stopped, true, said(out)) })
				}}
		}
		return outcome
	}, s.reload)
}

// Shares one of your skills in steps: first where, either GitHub as a pull request to a skills repository or ClawHub. For GitHub, then the
// repository. Then the publish, with its progress lines on a page
func (s *screen) publish(skill *skillsv1.Skill) tea.Cmd {
	if skill == nil {
		return nil
	}
	return s.publishTo(s.kit.Flow(s.hub, "Publish "+plain(skill.GetName())), skill.GetName(), filepath.Dir(skill.GetPath()))
}

// Shares a skill folder in steps, the folder asked first: one in the skills folder by its path there, or any other by its full path
func (s *screen) publishFolder() tea.Cmd {
	f := s.kit.Flow(s.hub, "Publish a folder")
	field := cards.Field{ID: "folder", Label: "Folder", Path: cards.PathFolder, Required: true,
		Help: "The skill's folder, as a full path or a folder inside your skills folder."}
	return f.Ask("", []cards.Field{field}, "Next", func(values map[string]string) tea.Cmd {
		dir := strings.TrimSpace(values["folder"])
		return s.publishTo(f, filepath.Base(filepath.Clean(dir)), dir)
	})
}

// Publish steps after choosing what to publish: where to, the repository for GitHub, then publishing the folder with its progress lines on
// a page. A folder typed with ~ is expanded during the publish, off the UI loop. The skill's name reads safe to draw
func (s *screen) publishTo(f *tui.Flow, name, dir string) tea.Cmd {
	shown := plain(name)
	run := func(to, repo string) tea.Cmd {
		scope := s.scope()
		return tea.Batch(f.End(), s.checkedJob("Publishing "+shown, "Published "+shown+".",
			func(say func(*skillsv1.Line)) (bool, error) {
				request := &skillsv1.PublishRequest{Scope: scope, Path: fsx.ExpandHome(dir), To: to, Repo: repo}
				stream, err := s.service.Publish(s.kit.Env.Ctx, request)
				if err != nil {
					return false, err
				}
				defer stream.Close()
				final, err := receive(stream.Receive, say)
				return final.GetOk(), err
			}, nil))
	}
	places := []tui.Choice{
		{ID: "github", Title: "GitHub", Detail: "A pull request to a repository of skills"},
		{ID: "clawhub", Title: "ClawHub", Detail: "The ClawHub registry of skills", Verb: "Publish"},
	}
	return f.Pick("Where to share "+shown+".", places, "", func(choice tui.Choice) tea.Cmd {
		if choice.ID != "github" {
			return run(choice.ID, "")
		}
		repo := cards.Field{ID: "repo", Label: "Repository", Check: func(typed string) string {
			if owner, name, ok := strings.Cut(strings.TrimSpace(typed), "/"); !ok || owner == "" || name == "" || strings.Contains(name, "/") {
				return "owner/name"
			}
			return ""
		}, Help: "The GitHub repository of skills the pull request goes to."}
		return f.Ask("", []cards.Field{repo}, "Publish", func(values map[string]string) tea.Cmd {
			return run("github", strings.TrimSpace(values["repo"]))
		})
	})
}
