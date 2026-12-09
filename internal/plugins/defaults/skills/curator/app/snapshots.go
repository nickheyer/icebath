package app

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	curatorv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/curator/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Argument to /curator that opens the snapshots
const snapshotsArg = "snapshots"

// purpose returns a snapshot row's reason: the run it preceded when the history still has that run, otherwise the stored reason safe to
// draw
func (p *page) purpose(snap *curatorv1.Snapshot) string {
	if id := snap.GetRun(); id != "" {
		if run := p.find(id); run != nil {
			if on := strs.On(run.GetStarted().AsTime()); on != "" {
				return "Before the run " + on
			}
		}
		return "Before a run"
	}
	return cmp.Or(plain(snap.GetReason()), "Taken by hand")
}

// snapshotCells returns a snapshot's row: when it was taken, why, how many skills it holds and its size
func (p *page) snapshotCells(snap *curatorv1.Snapshot, t theme.Theme) []string {
	return []string{strs.When(snap.GetCreated().AsTime()), p.purpose(snap), strs.Count(int(snap.GetSkillFiles()), "skill"),
		render.Dim(strs.Bytes(snap.GetBytes()), t)}
}

// snapshotDetail returns the lines under the list about a snapshot: why it was taken, what it holds and the id it is kept as, safe to draw
func (p *page) snapshotDetail(snap *curatorv1.Snapshot, t theme.Theme) []string {
	return []string{p.purpose(snap) + ".", render.Dim("Holds "+strs.Count(int(snap.GetSkillFiles()), "skill")+" in "+
		strs.Bytes(snap.GetBytes())+". Kept as "+plain(snap.GetId())+".", t)}
}

// snapSummary returns the Restore row's detail lines on a snapshot's page: what the snapshot is and has, and how many files changed between
// it and the skills or the snapshot it is set against
func (p *page) snapSummary(snap *curatorv1.Snapshot, diff *curatorv1.SnapshotDiffResponse, t theme.Theme) []string {
	lines := []string{p.purpose(snap) + ", " + strs.When(snap.GetCreated().AsTime()) + ". Has " +
		strs.Count(int(snap.GetSkillFiles()), "skill") + " in " + strs.Bytes(snap.GetBytes()) + "."}
	against := "your current skills"
	if other := plain(diff.GetAgainst()); other != "" {
		against = "the snapshot taken after it, " + other
	}
	changed := len(diff.GetChanges())
	if changed == 0 {
		return append(lines, render.Dim("Nothing changed between it and "+against+".", t))
	}
	return append(lines, render.Dim(strs.Count(changed, "file")+" of "+strs.Count(len(diff.GetSkills()), "skill")+
		" changed between it and "+against+".", t))
}

// restoring is the question asked before every skill, or the skill folder when it is not empty, goes back to the snapshot's copy
func restoring(snap *curatorv1.Snapshot, folder string) cards.Question {
	text := "Put every skill back as it was on " + strs.When(snap.GetCreated().AsTime()) + "? Skills made since go."
	if folder != "" {
		text = "Put " + plain(folder) + " back as it was on " + strs.When(snap.GetCreated().AsTime()) + "? A skill made there since goes."
	}
	return cards.Question{Text: text + " A snapshot of your current skills is taken first, so you can undo this.", Verb: "Restore"}
}

// changeCells returns a changed file's row on a snapshot's page: what happened to it, its path and how many lines changed
func changeCells(change *curatorv1.FileChange, t theme.Theme) []string {
	return []string{changeWord(change.GetKind(), t), plain(change.GetPath()), render.Dim(lineCount(change.GetDiff()), t)}
}

// folderTitle returns the heading for a changed file's skill folder, safe to draw, or Other files for a file outside any skill
func folderTitle(folder string) string {
	if folder == "" {
		return "Other files"
	}
	return plain(folder)
}

// The snapshots of the skills, newest first: enter reads what changed since one and puts the skills or one skill back, alt+n takes one by
// hand, ctrl+d removes one
func (p *page) snapshots() tea.Cmd {
	t := p.kit.Env.Theme
	var (
		listed  *curatorv1.SnapshotsResponse
		loaded  bool
		failure error
		list    *cards.List
	)
	var load func() tea.Cmd
	load = func() tea.Cmd {
		request := &curatorv1.SnapshotsRequest{Profile: p.profile}
		return tui.AsyncTo(list, func() func() tea.Cmd {
			response, err := p.service.Snapshots(p.kit.Env.Ctx, request)
			return func() tea.Cmd {
				loaded, failure = true, err
				if err != nil {
					return p.hub.Fail(lang.Reason(err))
				}
				listed = response
				return nil
			}
		})
	}
	take := func() tea.Cmd {
		f := p.kit.Flow(p.hub, "Create snapshot")
		return f.Ask("", []cards.Field{{ID: "reason", Label: "Reason", Kind: cards.FieldText,
			Help: "Kept with the snapshot."}}, "Take",
			func(values map[string]string) tea.Cmd {
				p.hub.Busy("Taking a snapshot...")
				request := &curatorv1.TakeSnapshotRequest{Profile: p.profile, Reason: strings.TrimSpace(values["reason"])}
				return tui.Call(p.hub, func() (*curatorv1.ChangeResponse, error) {
					return p.service.TakeSnapshot(p.kit.Env.Ctx, request)
				}, func(response *curatorv1.ChangeResponse) tea.Cmd {
					return tea.Batch(f.End(), load(), p.hub.Done(response.GetMessage()))
				})
			})
	}
	shown := func() []*curatorv1.Snapshot { return listed.GetSnapshots() }
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Snapshots",
		Glyph:   t.Glyphs.Findings,
		Key:     Screen + ":" + snapshotsArg,
		Context: cards.HubContext,
		Primary: "hub.use",
		// The frame's trailer shows the snapshot limit while runs take a snapshot first.
		Status: func() string {
			if !loaded || failure != nil || !listed.GetEnabled() {
				return ""
			}
			return "Keeps the newest " + strs.Count(int(listed.GetKeep()), "snapshot")
		},
		Columns: []render.Column{{}, {Flex: 1}, {}, {}},
		Rows: func() [][]string {
			rows := make([][]string, len(shown()))
			for i, snap := range shown() {
				rows[i] = p.snapshotCells(snap, t)
			}
			return rows
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(shown()) {
				return nil
			}
			return p.snapshotDetail(shown()[i], t)
		},
		Empty: func() string {
			return tui.Waiting(loaded, failure, "No snapshots yet.")
		},
		Free: map[string]bool{"hub.add": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown()) {
				return []wm.Hint{{Action: "hub.add", Label: "create"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "hub.add", Label: "create"}, {Action: "hub.remove", Label: "remove"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(shown()) {
					return nil
				}
				return p.snapshotPage(shown()[i].GetId(), load)
			},
			"hub.add": func(*cards.List, int) tea.Cmd { return take() },
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(shown()) {
					return nil
				}
				snap := shown()[i]
				l.Confirm(cards.Question{Text: "Remove the snapshot of " + strs.When(snap.GetCreated().AsTime()) + "? It can't put your " +
					"skills back then.", Verb: "Remove", Deletes: true}, func() tea.Cmd { return p.removeSnapshot(snap.GetId(), load) })
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return load() },
		},
	})
	list.ToggleDetail()
	return tea.Batch(p.hub.Push(list), load())
}

// Removes the snapshot with the id, then calls reread to read the snapshot list again and says what was done
func (p *page) removeSnapshot(id string, reread func() tea.Cmd) tea.Cmd {
	p.hub.Busy("Removing...")
	request := &curatorv1.SnapshotRequest{Profile: p.profile, Id: id}
	return tui.Call(p.hub, func() (*curatorv1.ChangeResponse, error) {
		return p.service.RemoveSnapshot(p.kit.Env.Ctx, request)
	}, func(response *curatorv1.ChangeResponse) tea.Cmd {
		return tea.Batch(reread(), p.hub.Done(response.GetMessage()))
	})
}

// Snapshot page row: a job on the snapshot, or a file that changed since, with its skill folder
type snapRow struct {
	job    *job
	change *curatorv1.FileChange
	folder string
}

// snapshotPage opens a page for one snapshot: what changed since, skill by skill with a diff for each file, putting every skill or one
// skill back to its snapshot copy, and removing the snapshot. reread reads the snapshot list again, nil when the page was opened from
// elsewhere
func (p *page) snapshotPage(id string, reread func() tea.Cmd) tea.Cmd {
	t := p.kit.Env.Theme
	var (
		snap    *curatorv1.Snapshot
		diff    *curatorv1.SnapshotDiffResponse
		loaded  bool
		failure error
		list    *cards.List
		shown   []snapRow
	)
	if reread == nil {
		reread = func() tea.Cmd { return nil }
	}
	// The snapshot is read from the list, so a page opened from a run knows it too, then what changed since it
	load := func() tea.Cmd {
		return tui.AsyncTo(list, func() func() tea.Cmd {
			var found *curatorv1.Snapshot
			listed, err := p.service.Snapshots(p.kit.Env.Ctx, &curatorv1.SnapshotsRequest{Profile: p.profile})
			if err == nil {
				for _, s := range listed.GetSnapshots() {
					if s.GetId() == id {
						found = s
					}
				}
			}
			var changed *curatorv1.SnapshotDiffResponse
			if err == nil {
				changed, err = p.service.SnapshotDiff(p.kit.Env.Ctx, &curatorv1.SnapshotRequest{Profile: p.profile, Id: id})
			}
			return func() tea.Cmd {
				loaded, failure = true, err
				if err != nil {
					return p.hub.Fail(lang.Reason(err))
				}
				snap, diff = found, changed
				return nil
			}
		})
	}
	// summary returns the Restore row's detail lines: what the snapshot is and has, and how many files changed since.
	summary := func() []string { return p.snapSummary(snap, diff, t) }
	// Puts one skill folder back, or every skill when the folder is empty, after a question, then reads everything the restore changed again
	restore := func(l *cards.List, folder string) {
		l.Confirm(restoring(snap, folder), func() tea.Cmd {
			p.hub.Busy("Putting back...")
			request := &curatorv1.RestoreSnapshotRequest{Profile: p.profile, Id: id, Folder: folder}
			return tui.Call(p.hub, func() (*curatorv1.ChangeResponse, error) {
				return p.service.RestoreSnapshot(p.kit.Env.Ctx, request)
			}, func(response *curatorv1.ChangeResponse) tea.Cmd {
				return tea.Batch(load(), reread(), p.load(func() tea.Cmd { return p.hub.Done(response.GetMessage()) }))
			})
		})
	}
	rows := func() []snapRow {
		if snap == nil {
			return nil
		}
		out := []snapRow{
			{job: &job{title: "Restore", about: "Put every skill back as this snapshot has it", verb: "restore",
				run: func(l *cards.List) tea.Cmd { restore(l, ""); return nil }, lines: summary()}},
			{job: &job{title: "Remove", about: "Remove this snapshot", verb: "remove", run: func(l *cards.List) tea.Cmd {
				l.Confirm(cards.Question{Text: "Remove this snapshot? It can't put your skills back then.", Verb: "Remove", Deletes: true},
					func() tea.Cmd { return tea.Batch(p.hub.Pop(), p.removeSnapshot(id, reread)) })
				return nil
			}}},
		}
		var changes []snapRow
		for _, change := range diff.GetChanges() {
			changes = append(changes, snapRow{change: change, folder: skillOf(change.GetPath(), diff.GetSkills())})
		}
		// Files grouped by skill, the skills sorted by folder, and files outside any skill last
		last := func(r snapRow) int {
			if r.folder == "" {
				return 1
			}
			return 0
		}
		slices.SortStableFunc(changes, func(a, b snapRow) int {
			return cmp.Or(cmp.Compare(last(a), last(b)), cmp.Compare(a.folder, b.folder))
		})
		return append(out, changes...)
	}
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Snapshot of " + plain(id),
		Glyph:   t.Glyphs.Findings,
		Key:     Screen + ":snapshot:" + id,
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: []render.Column{{}, {Flex: 1}, {}},
		Rows: func() [][]string {
			shown = rows()
			cells := make([][]string, len(shown))
			for i, r := range shown {
				if r.job != nil {
					cells[i] = []string{r.job.title, r.job.about, ""}
					continue
				}
				cells[i] = changeCells(r.change, t)
			}
			return cells
		},
		Group: func(i int) string {
			if shown[i].job != nil {
				return "Snapshot"
			}
			return folderTitle(shown[i].folder)
		},
		Words: func(i int) string {
			if r := shown[i]; r.change != nil {
				return r.folder + " " + r.change.GetPath()
			}
			return ""
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(shown) {
				return nil
			}
			if r := shown[i]; r.change != nil {
				return diffLines(r.change, t)
			}
			return append(append([]string(nil), shown[i].job.lines...), shown[i].job.about+".")
		},
		Empty: func() string {
			if loaded && failure == nil && snap == nil {
				return "Snapshot not found: " + plain(id)
			}
			return tui.Waiting(loaded, failure, "")
		},
		Free: map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return []wm.Hint{}
			}
			switch r := shown[i]; {
			case r.job != nil:
				return []wm.Hint{{Action: "hub.use", Label: r.job.verb}}
			case r.folder != "":
				return []wm.Hint{{Action: "hub.use", Label: "put back " + plain(r.folder)}}
			}
			return []wm.Hint{}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				switch r := shown[i]; {
				case r.job != nil:
					return r.job.run(l)
				case r.folder != "":
					restore(l, r.folder)
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return load() },
		},
	})
	list.ToggleDetail()
	return tea.Batch(p.hub.Push(list), load())
}

// skillOf returns the changed skill folder a file belongs to: the longest folder that contains it, or empty when none does
func skillOf(file string, folders []string) string {
	found := ""
	for _, folder := range folders {
		if strings.HasPrefix(file, folder+"/") && len(folder) > len(found) {
			found = folder
		}
	}
	return found
}

// changeWord returns the coloured row word for a file change kind: added, removed or changed
func changeWord(kind string, t theme.Theme) string {
	switch kind {
	case "added":
		return render.Good("Added", t)
	case "removed":
		return render.Bad("Removed", t)
	}
	return render.Warm("Changed", t)
}

// How many lines a diff adds and takes out, as words. Empty for a file that is not text. The names of the two copies come before its first
// part alone, so a line of a part reading "---", such as a frontmatter's fence taken out, is a line taken out
func lineCount(diff string) string {
	added, removed, parts := 0, 0, false
	for line := range strings.Lines(diff) {
		switch {
		case strings.HasPrefix(line, "@@"):
			parts = true
		case !parts && (strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---")):
		case strings.HasPrefix(line, "+"):
			added++
		case strings.HasPrefix(line, "-"):
			removed++
		}
	}
	if added == 0 && removed == 0 {
		return ""
	}
	return "+" + strconv.Itoa(added) + " -" + strconv.Itoa(removed)
}

// diffLines returns what changed in a file: its diff in color and tabs expanded, each part headed by the line it starts at, and the names
// of the two copies dim before the first part. The detail pane wraps them to its width. The skill files wrote the diff, so its path and its
// text are made safe to draw first, and a carriage return in it breaks the line
func diffLines(change *curatorv1.FileChange, t theme.Theme) []string {
	said := []string{render.Heading(plain(change.GetPath()), t)}
	text := strings.TrimRight(drawable(change.GetDiff()), "\n")
	if text == "" {
		said = append(said, render.Dim("Not text, so no change is shown.", t))
	}
	parts := false
	for line := range strings.SplitSeq(text, "\n") {
		line = render.Untab(line)
		switch {
		case text == "":
		case strings.HasPrefix(line, "@@"):
			parts = true
			said = append(said, render.Dim(hunkStart(line), t))
		case !parts && (strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---")):
			said = append(said, render.Dim(line, t))
		case strings.HasPrefix(line, "+"):
			said = append(said, render.Good(line, t))
		case strings.HasPrefix(line, "-"):
			said = append(said, render.Bad(line, t))
		default:
			said = append(said, line)
		}
	}
	return said
}

// Where a part of a unified diff starts in the newer copy, in words, from its @@ line. The line itself when it can't be read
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
