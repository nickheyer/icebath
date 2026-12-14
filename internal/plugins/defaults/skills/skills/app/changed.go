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

// Opens the "Skills you changed" page for edited/local skills, snapshots, publishing, and built-in sync controls.
func (s *screen) changed() tea.Cmd {
	t := s.kit.Env.Theme
	var shown []*skillsv1.Skill
	var acts []*act
	// Cached table cells stamped with load generation and theme ID.
	var made cached
	var list *cards.List
	list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   "Skills you changed",
		Glyph:   t.Glyphs.Ext,
		Key:     Screen + ":changed",
		Context: cards.HubContext,
		Primary: "hub.use",
		// Show the changed skill count in the footer.
		Status:  func() string { return strs.Count(len(s.yours()), "skill") + " changed" },
		Columns: configapp.Columns,
		Rows: func() [][]string {
			cur := s.kit.Env.Theme
			if look := cur.ID(); !made.ok || made.gen != s.gen || made.look != look {
				shown, acts = s.yours(), s.keepActs()
				rows := make([][]string, 0, len(shown)+len(acts))
				for _, skill := range shown {
					rows = append(rows, []string{plain(skill.GetName()), "", skillState(skill.GetShown(), cur)})
				}
				for _, a := range acts {
					mark := ""
					if a.opens {
						mark = render.Dim(cur.Glyphs.Forward, cur)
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

// Returns management actions for publishing, snapshots, built-in sync, and official skill repair.
func (s *screen) keepActs() []*act {
	acts := []*act{
		{title: "Publish a folder", about: "Publishes a skill folder to GitHub or ClawHub.", verb: "publish",
			opens: true, run: func(*cards.List) tea.Cmd { return s.publishFolder() }, group: madeGroup},
		{title: "Save the list", about: "Exports hub skills and sources to a snapshot file.", verb: "save", opens: true,
			run: func(*cards.List) tea.Cmd { return s.export() }, group: copiesGroup},
		{title: "Install from a list", about: "Adds sources and installs skills from a saved snapshot file.", verb: "install", opens: true,
			run: func(*cards.List) tea.Cmd { return s.importList() }, group: copiesGroup},
	}
	if s.state.GetOptedOut() {
		acts = append(acts, &act{title: "Copy built-in skills again", about: "Resumes copying and updating built-in skills in this profile.",
			verb: "copy", run: func(*cards.List) tea.Cmd { return s.optOut(false) }, group: copiesGroup},
			&act{title: "Remove unedited copies", about: "Deletes unmodified built-in skill copies while keeping edited skills.",
				verb: "remove", run: func(l *cards.List) tea.Cmd { return s.removePristine(l) }, group: copiesGroup})
	} else {
		acts = append(acts, &act{title: "Stop copying built-in skills", about: "Stops copying or updating built-in skills in this profile.",
			verb: "stop", run: func(l *cards.List) tea.Cmd {
				l.Confirm(cards.Question{Text: "Stop copying built-in skills into this profile? Existing copies remain, but will no longer update.",
					Verb: "Stop copying"}, func() tea.Cmd { return s.optOut(true) })
				return nil
			}, group: copiesGroup})
	}
	return append(acts, &act{title: "Repair official skills", about: "Backfills hub records for official skills or restores their official copies.",
		verb: "repair", opens: true, run: func(l *cards.List) tea.Cmd { return s.repairOfficial(l) },
		group: copiesGroup})
}

// Confirms and deletes unmodified built-in skill copies from the profile.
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
					return s.hub.Done("Removed " + strs.Count(len(removed.GetRemoved()), "unmodified built-in skill") + ".")
				})
			})
		})
		return nil
	})
}

// Builds the confirmation prompt before deleting unmodified built-in skills.
func pristine(names []string) cards.Question {
	return cards.Question{Text: "Delete " + strs.Count(len(names), "unmodified built-in skill") + "? " + strs.And(plainAll(names)) + ".",
		Verb: "Delete", Deletes: true}
}

// Prompts whether to backfill hub metadata for official skills or restore official copies.
func (s *screen) repairOfficial(l *cards.List) tea.Cmd {
	choices := []tui.Choice{
		{ID: "record", Title: "Record them", Detail: "Marks existing official skills as hub-installed so updates reach them",
			Verb: "Record"},
		{ID: "restore", Title: "Restore official copies", Detail: "Restores bundled official skills after confirmation", Verb: "Restore"},
	}
	intro := []string{"Choose what to do with this profile's official skills."}
	return s.kit.PickFrom(s.hub, "Repair official skills", intro, "repair", choices, "", func(choice tui.Choice) tea.Cmd {
		if choice.ID != "restore" {
			return s.repair("all", false)
		}
		l.Confirm(cards.Question{Text: "Restore official copies of all official skills? Missing ones will be installed, and existing copies " +
			"will be backed up first.", Verb: "Restore"}, func() tea.Cmd { return s.repair("all", true) })
		return nil
	})
}

// Repairs one or all official skills by backfilling hub metadata or restoring official copies.
func (s *screen) repair(name string, restore bool) tea.Cmd {
	every := name == "all"
	switch {
	case !restore:
		s.hub.Busy("Looking for official skills...")
	case every:
		s.hub.Busy("Restoring official skills...")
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
			note = "Restored official skill " + name + "."
		case restore && len(restored) > 0:
			note = "Restored " + strs.Count(len(restored), "official skill") + ": " + strs.And(restored) + "."
		case restore:
			note = "All official skills are already in place."
		case len(recorded) > 0:
			note = "Recorded " + strs.And(recorded) + " as installed from the skill hub."
		default:
			note = "Every official skill in this profile is recorded already."
		}
		switch backed := len(response.GetBackedUp()); {
		case backed == 1:
			note += " Backed up your copy to " + response.GetBackupDir() + "."
		case backed > 1:
			note += " Backed up your copies to " + response.GetBackupDir() + "."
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

// Displays the sync result, surfacing any warnings or manual follow-up items as an error banner.
func (s *screen) copied(message string, synced *skillsv1.Synced) tea.Cmd {
	if problems := synced.GetProblems(); len(problems) > 0 {
		return s.hub.Fail(strings.Join(append([]string{message}, problems...), " "))
	}
	return s.hub.Done(message)
}

// Displays the diff between a profile's modified built-in skill and the bundled copy.
func (s *screen) diff(name string) tea.Cmd {
	s.hub.Busy("Comparing " + plain(name) + "...")
	request := &skillsv1.DiffRequest{Scope: s.scope(), Name: name}
	return tui.Call(s.hub, func() (*skillsv1.DiffResponse, error) {
		return s.service.Diff(s.kit.Env.Ctx, request)
	}, func(response *skillsv1.DiffResponse) tea.Cmd {
		s.hub.Quiet()
		files := response.GetFiles()
		if len(files) == 0 {
			return s.hub.Done(name + " matches the bundled copy.")
		}
		return s.drawnPage("Changes to "+name, Screen+":diff", func(w int, t theme.Theme) []string { return diffLines(files, w, t) })
	})
}

// Renders sanitized unified diffs and file statuses wrapped to the viewport width.
func diffLines(files []*skillsv1.FileDiff, w int, t theme.Theme) []string {
	blocks := [][]string{{"Your copy differs in " + strs.Count(len(files), "file") + "."}}
	for _, file := range files {
		said := []string{render.Heading(plain(file.GetPath()), t)}
		switch file.GetStatus() {
		case "modified":
			// Omit ---/+++ header lines since the file heading already identifies the file.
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
			said = append(said, render.Bad("Only in the bundled copy.", t))
		default:
			said = append(said, render.Warm("Binary file; diff not shown.", t))
		}
		blocks = append(blocks, said)
	}
	// Wrap rendered diff blocks to the page width.
	return render.Item("", render.Blocks(blocks...), w)
}

// Formats the starting line number from a unified diff hunk header.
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

// Validates that a typed file path is absolute.
func whole(typed string) string {
	if !absolute(typed) {
		return "Enter the file's full path, starting with / or ~, such as ~/skills-list.json."
	}
	return ""
}

// Reports whether a path is absolute (ignoring unexpanded ~user paths).
func absolute(typed string) bool {
	typed = strings.TrimSpace(typed)
	return strings.HasPrefix(typed, "/") || filepath.IsAbs(fsx.ExpandHome(typed))
}

// Prompts for a path and exports installed hub skills and taps to a snapshot file.
func (s *screen) export() tea.Cmd {
	field := cards.Field{Label: "File", Path: cards.PathFile, Check: whole,
		Help: "Where to save your skills from the hub and your sources."}
	return s.kit.Ask(s.hub, "Save the list", field, "Save", func(typed string) tea.Cmd {
		s.hub.Busy("Saving the list...")
		request := &skillsv1.ExportRequest{Scope: s.scope()}
		// Captures both the RPC response and expanded output path from the background call.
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

// Prompts for a snapshot file, adds its taps, and installs its skills on a job page.
func (s *screen) importList() tea.Cmd {
	field := cards.Field{Label: "File", Path: cards.PathFile, Check: whole,
		Help: "A snapshot file created by Save the list."}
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

// Reads and parses a saved skill snapshot file from path.
func readList(path string) (hub.Snapshot, error) {
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return hub.Snapshot{}, errors.New("File not found: " + path + ".")
	case err != nil:
		return hub.Snapshot{}, err
	}
	snap, err := hub.ReadSnapshot(data)
	if err != nil {
		return hub.Snapshot{}, errors.New(path + " is not a valid skill snapshot.")
	}
	return snap, nil
}

// Tracks snapshot install results, including failures and scan-blocked skills eligible for force-install.
type fromList struct {
	empty   bool
	failed  []string
	stopped []hub.SnapshotSkill
}

// Installs snapshot skills sequentially without prompts, optionally bypassing scan blocks.
func (s *screen) installAll(scope *skillsv1.Scope, skills []hub.SnapshotSkill, force bool, say func(*skillsv1.Line)) (fromList, error) {
	var out fromList
	for _, skill := range skills {
		if skill.Identifier == "" {
			say(&skillsv1.Line{Text: "Skipped " + cmp.Or(skill.Name, "an unnamed skill") + " (missing identifier).", Tone: skillsv1.Tone_TONE_WARN})
			continue
		}
		label := cmp.Or(skill.Name, skill.Identifier)
		say(&skillsv1.Line{Text: label, Tone: skillsv1.Tone_TONE_HEADING})
		request := &skillsv1.StageRequest{Scope: scope, Identifier: skill.Identifier, Category: skill.Category, Yes: true, Force: force}
		// Preserve user-assigned names for URL skills if SKILL.md omits a name.
		if skill.Source == "url" {
			request.Name = skill.Name
		}
		final, err := s.stageNow(request, say)
		switch {
		case err != nil && s.kit.Env.Ctx.Err() != nil:
			return out, err
		case err != nil:
			// Continue installing remaining skills even if one fetch or stage fails.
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

// Streams a single stage request without prompts and returns the final response.
func (s *screen) stageNow(request *skillsv1.StageRequest, say func(*skillsv1.Line)) (*skillsv1.StageResponse, error) {
	stream, err := s.service.Stage(s.kit.Env.Ctx, request)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	return receive(stream.Receive, say)
}

// Runs a snapshot install job and offers to force-install any scan-blocked skills.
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
		outcome := tui.Outcome{Problems: true, Note: "Failed to install: " + strs.And(plainAll(result.failed)) + ". See details above."}
		if stopped := result.stopped; len(stopped) > 0 {
			what := "the " + strs.Count(len(stopped), "scan-blocked skill")
			if len(stopped) == 1 {
				what = plain(cmp.Or(stopped[0].Name, stopped[0].Identifier))
			}
			outcome.Next = &tui.Next{Label: "install anyway", Question: &cards.Question{
				Text: "Force-install " + what + "? Security scan findings are listed above.", Verb: "Install"},
				Run: func() tea.Cmd {
					scope := s.scope()
					return s.listJob("Installing anyway", func(out tui.Output) (fromList, error) { return s.installAll(scope, stopped, true, said(out)) })
				}}
		}
		return outcome
	}, s.reload)
}

// Walks the user through publishing a skill to GitHub or ClawHub.
func (s *screen) publish(skill *skillsv1.Skill) tea.Cmd {
	if skill == nil {
		return nil
	}
	return s.publishTo(s.kit.Flow(s.hub, "Publish "+plain(skill.GetName())), skill.GetName(), filepath.Dir(skill.GetPath()))
}

// Prompts for a skill folder path and runs the publish flow.
func (s *screen) publishFolder() tea.Cmd {
	f := s.kit.Flow(s.hub, "Publish a folder")
	field := cards.Field{ID: "folder", Label: "Folder", Path: cards.PathFolder, Required: true,
		Help: "Full path or relative path inside your skills directory."}
	return f.Ask("", []cards.Field{field}, "Next", func(values map[string]string) tea.Cmd {
		dir := strings.TrimSpace(values["folder"])
		return s.publishTo(f, filepath.Base(filepath.Clean(dir)), dir)
	})
}

// Prompts for destination and optional GitHub repo, then streams the publish job.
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
		{ID: "github", Title: "GitHub", Detail: "Open a pull request to a skills repository"},
		{ID: "clawhub", Title: "ClawHub", Detail: "Publish to the ClawHub skill registry", Verb: "Publish"},
	}
	return f.Pick("Choose where to publish "+shown+".", places, "", func(choice tui.Choice) tea.Cmd {
		if choice.ID != "github" {
			return run(choice.ID, "")
		}
		repo := cards.Field{ID: "repo", Label: "Repository", Check: func(typed string) string {
			if owner, name, ok := strings.Cut(strings.TrimSpace(typed), "/"); !ok || owner == "" || name == "" || strings.Contains(name, "/") {
				return "owner/name"
			}
			return ""
		}, Help: "Target GitHub repository (owner/name) for the pull request."}
		return f.Ask("", []cards.Field{repo}, "Publish", func(values map[string]string) tea.Cmd {
			return run("github", strings.TrimSpace(values["repo"]))
		})
	})
}
