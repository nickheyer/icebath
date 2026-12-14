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

// purpose returns a snapshot's display reason: the associated run timestamp if present in history,
// or the sanitized user reason (defaulting to "Manual snapshot").
func (p *page) purpose(snap *curatorv1.Snapshot) string {
	if id := snap.GetRun(); id != "" {
		if run := p.find(id); run != nil {
			if on := strs.On(run.GetStarted().AsTime()); on != "" {
				return "Before run " + on
			}
		}
		return "Before a run"
	}
	return cmp.Or(plain(snap.GetReason()), "Manual snapshot")
}

// snapshotCells returns table row cells for a snapshot: timestamp, reason, skill count, and size.
func (p *page) snapshotCells(snap *curatorv1.Snapshot, t theme.Theme) []string {
	return []string{strs.When(snap.GetCreated().AsTime()), p.purpose(snap), strs.Count(int(snap.GetSkillFiles()), "skill"),
		render.Dim(strs.Bytes(snap.GetBytes()), t)}
}

// snapshotDetail returns sanitized detail lines displayed below the selected snapshot row.
func (p *page) snapshotDetail(snap *curatorv1.Snapshot, t theme.Theme) []string {
	return []string{p.purpose(snap) + ".", render.Dim("Contains "+strs.Count(int(snap.GetSkillFiles()), "skill")+" ("+
		strs.Bytes(snap.GetBytes())+"). ID "+plain(snap.GetId())+".", t)}
}

// snapSummary returns detail lines for the Restore action, summarizing snapshot contents and file changes.
func (p *page) snapSummary(snap *curatorv1.Snapshot, diff *curatorv1.SnapshotDiffResponse, t theme.Theme) []string {
	lines := []string{p.purpose(snap) + ", " + strs.When(snap.GetCreated().AsTime()) + ". Contains " +
		strs.Count(int(snap.GetSkillFiles()), "skill") + " (" + strs.Bytes(snap.GetBytes()) + ")."}
	against := "current skills"
	if other := plain(diff.GetAgainst()); other != "" {
		against = "snapshot " + other
	}
	changed := len(diff.GetChanges())
	if changed == 0 {
		return append(lines, render.Dim("No changes compared to "+against+".", t))
	}
	return append(lines, render.Dim(strs.Count(changed, "file")+" across "+strs.Count(len(diff.GetSkills()), "skill")+
		" changed compared to "+against+".", t))
}

// restoring builds the confirmation prompt before restoring all skills or a specific skill directory.
func restoring(snap *curatorv1.Snapshot, folder string) cards.Question {
	text := "Restore all skills to " + strs.When(snap.GetCreated().AsTime()) + "? Any skills added since then will be removed."
	if folder != "" {
		text = "Restore " + plain(folder) + " to " + strs.When(snap.GetCreated().AsTime()) + "? Any skill added there since then will be removed."
	}
	return cards.Question{Text: text + " A snapshot of current skills is created first so you can undo this.", Verb: "Restore"}
}

// changeCells returns table row cells for a changed file: status label, sanitized path, and line diff counts.
func changeCells(change *curatorv1.FileChange, t theme.Theme) []string {
	return []string{changeWord(change.GetKind(), t), plain(change.GetPath()), render.Dim(lineCount(change.GetDiff()), t)}
}

// folderTitle returns the sanitized skill folder heading, or "Other files" for files outside any skill.
func folderTitle(folder string) string {
	if folder == "" {
		return "Other files"
	}
	return plain(folder)
}

// snapshots opens the snapshots list page (newest first) supporting diff inspection, creation, and deletion.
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
				if err == nil {
					listed = response
				}
				list.Refresh()
				if err != nil {
					return p.hub.Fail(lang.Reason(err))
				}
				return nil
			}
		})
	}
	take := func() tea.Cmd {
		f := p.kit.Flow(p.hub, "Create snapshot")
		return f.Ask("", []cards.Field{{ID: "reason", Label: "Reason", Kind: cards.FieldText,
			Help: "Saved with the snapshot."}}, "Create",
			func(values map[string]string) tea.Cmd {
				p.hub.Busy("Creating snapshot...")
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
		// Show the configured snapshot retention limit in the status bar.
		Status: func() string {
			if !loaded || failure != nil || !listed.GetEnabled() {
				return ""
			}
			return "Retains the newest " + strs.Count(int(listed.GetKeep()), "snapshot")
		},
		Columns: []render.Column{{}, {Flex: 1}, {}, {}},
		Rows: func() [][]string {
			now := p.kit.Env.Theme
			rows := make([][]string, len(shown()))
			for i, snap := range shown() {
				rows[i] = p.snapshotCells(snap, now)
			}
			return rows
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(shown()) {
				return nil
			}
			return p.snapshotDetail(shown()[i], p.kit.Env.Theme)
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
				l.Confirm(cards.Question{Text: "Remove the snapshot from " + strs.When(snap.GetCreated().AsTime()) + "? You will no longer be able " +
					"to restore to it.", Verb: "Remove", Deletes: true}, func() tea.Cmd { return p.removeSnapshot(snap.GetId(), load) })
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return load() },
		},
	})
	list.ToggleDetail()
	return tea.Batch(p.hub.Push(list), load())
}

// removeSnapshot deletes the snapshot by ID and reloads the snapshot list.
func (p *page) removeSnapshot(id string, reread func() tea.Cmd) tea.Cmd {
	p.hub.Busy("Removing...")
	request := &curatorv1.SnapshotRequest{Profile: p.profile, Id: id}
	return tui.Call(p.hub, func() (*curatorv1.ChangeResponse, error) {
		return p.service.RemoveSnapshot(p.kit.Env.Ctx, request)
	}, func(response *curatorv1.ChangeResponse) tea.Cmd {
		return tea.Batch(reread(), p.hub.Done(response.GetMessage()))
	})
}

// snapRow represents either a snapshot-level action or a changed file entry under its skill folder.
type snapRow struct {
	job    *job
	change *curatorv1.FileChange
	folder string
}

// snapshotPage opens the detail view for a single snapshot showing file diffs, per-skill or full restore, and deletion.
// reread refreshes the parent list view when opened from the snapshots list.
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
	// Load snapshot metadata and diff together so the page works even when opened directly from a run view.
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
				if err == nil {
					snap, diff = found, changed
				}
				list.Refresh()
				if err != nil {
					return p.hub.Fail(lang.Reason(err))
				}
				return nil
			}
		})
	}
	// summary returns detail lines summarizing snapshot metadata and diff counts.
	summary := func() []string { return p.snapSummary(snap, diff, p.kit.Env.Theme) }
	// Restore one skill folder (or all skills when empty) after confirmation, then reload state.
	restore := func(l *cards.List, folder string) {
		l.Confirm(restoring(snap, folder), func() tea.Cmd {
			p.hub.Busy("Restoring...")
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
			{job: &job{title: "Restore", about: "Restore all skills to this snapshot", verb: "restore",
				run: func(l *cards.List) tea.Cmd { restore(l, ""); return nil }, lines: summary()}},
			{job: &job{title: "Remove", about: "Remove this snapshot", verb: "remove", run: func(l *cards.List) tea.Cmd {
				l.Confirm(cards.Question{Text: "Remove this snapshot? You will no longer be able to restore to it.", Verb: "Remove", Deletes: true},
					func() tea.Cmd { return tea.Batch(p.hub.Pop(), p.removeSnapshot(id, reread)) })
				return nil
			}}},
		}
		var changes []snapRow
		for _, change := range diff.GetChanges() {
			changes = append(changes, snapRow{change: change, folder: skillOf(change.GetPath(), diff.GetSkills())})
		}
		// Group files by skill directory sorted alphabetically, placing ungrouped files at the end.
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
		Title:   "Snapshot " + plain(id),
		Glyph:   t.Glyphs.Findings,
		Key:     Screen + ":snapshot:" + id,
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: []render.Column{{}, {Flex: 1}, {}},
		Rows: func() [][]string {
			now := p.kit.Env.Theme
			shown = rows()
			cells := make([][]string, len(shown))
			for i, r := range shown {
				if r.job != nil {
					cells[i] = []string{r.job.title, r.job.about, ""}
					continue
				}
				cells[i] = changeCells(r.change, now)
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
				return diffLines(r.change, p.kit.Env.Theme)
			}
			if shown[i].job.title == "Restore" {
				return append(append([]string(nil), summary()...), shown[i].job.about+".")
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
				return []wm.Hint{{Action: "hub.use", Label: "restore " + plain(r.folder)}}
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

// skillOf returns the longest skill directory prefix matching file, or "" if none.
func skillOf(file string, folders []string) string {
	found := ""
	for _, folder := range folders {
		if strings.HasPrefix(file, folder+"/") && len(folder) > len(found) {
			found = folder
		}
	}
	return found
}

// changeWord returns the styled status label for a file change kind.
func changeWord(kind string, t theme.Theme) string {
	switch kind {
	case "added":
		return render.Good("Added", t)
	case "removed":
		return render.Bad("Removed", t)
	}
	return render.Warm("Changed", t)
}

// lineCount formats added and removed line counts from a unified diff, ignoring +++ / --- headers before the first hunk.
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

// diffLines formats a sanitized, colorized unified diff for detail rendering.
func diffLines(change *curatorv1.FileChange, t theme.Theme) []string {
	said := []string{render.Heading(plain(change.GetPath()), t)}
	text := strings.TrimRight(drawable(change.GetDiff()), "\n")
	if text == "" {
		said = append(said, render.Dim("Binary file or empty diff.", t))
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

// hunkStart formats the starting line number from a unified diff @@ header.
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
