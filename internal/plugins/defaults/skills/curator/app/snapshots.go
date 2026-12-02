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
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Word of /curator that opens the snapshots
const snapshotsArg = "snapshots"

// Width the diff of a changed file is wrapped at in the detail of its row
const diffWidth = 100

// What a snapshot was taken for, as its row reads: before the run of a time the history still holds, else the reason it keeps
func (p *page) purpose(snap *curatorv1.Snapshot) string {
	if id := snap.GetRun(); id != "" {
		if run := p.find(id); run != nil {
			return "Before the run of " + render.When(run.GetStarted().AsTime())
		}
		return "Before a run"
	}
	return cmp.Or(snap.GetReason(), "Taken by hand")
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
				if err == nil {
					listed = response
				}
				return nil
			}
		})
	}
	take := func() tea.Cmd {
		f := p.kit.Flow(p.hub, "Take a snapshot")
		return f.Ask("", []cards.Field{{ID: "reason", Label: "Reason", Kind: cards.FieldText,
			Help: "Kept with the snapshot, such as Before I tidy by hand. Left empty, it reads Taken by hand."}}, "Take",
			func(values map[string]string) tea.Cmd {
				p.hub.Busy("Taking a snapshot…")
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
		Intro: func() []string {
			lines := []string{"Copies of your skills taken before runs changed them, and by hand. Each shows what changed since, and puts " +
				"every skill or one skill back as it was."}
			switch {
			case !loaded || failure != nil:
			case listed.GetEnabled():
				lines = append(lines, render.Dim("A run that changes your skills takes one first. The newest "+
					strs.Count(int(listed.GetKeep()), "snapshot")+" are kept.", t))
			default:
				lines = append(lines, render.Warm("Runs take none first now, as Back up first is off. Those taken before stay until "+
					"removed.", t))
			}
			return lines
		},
		Columns: []render.Column{{}, {Flex: 1}, {}, {}},
		Rows: func() [][]string {
			rows := make([][]string, len(shown()))
			for i, snap := range shown() {
				rows[i] = []string{render.When(snap.GetCreated().AsTime()), p.purpose(snap), strs.Count(int(snap.GetSkillFiles()), "skill"),
					render.Dim(render.Bytes(snap.GetBytes()), t)}
			}
			return rows
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(shown()) {
				return nil
			}
			snap := shown()[i]
			return []string{p.purpose(snap) + ".", render.Dim("Holds "+strs.Count(int(snap.GetSkillFiles()), "skill")+" in "+
				render.Bytes(snap.GetBytes())+". Kept as "+snap.GetId()+".", t)}
		},
		Empty: func() string {
			return tui.Waiting(loaded, failure, "No snapshots yet. A run that changes your skills takes one first, or take one now.")
		},
		Free: map[string]bool{"hub.add": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown()) {
				return []wm.Hint{{Action: "hub.add", Label: "take one"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "hub.add", Label: "take one"}, {Action: "hub.remove", Label: "remove"}}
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
				l.Confirm(cards.Question{Text: "Remove the snapshot of " + render.When(snap.GetCreated().AsTime()) + "? It can't put your " +
					"skills back then.", Verb: "Remove", Deletes: true}, func() tea.Cmd { return p.removeSnapshot(snap.GetId(), load) })
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return load() },
		},
	})
	list.ToggleDetail()
	return tea.Batch(p.hub.Push(list), load())
}

// Removes the snapshot of the id, then reads the snapshots again with what was asked once they are read
func (p *page) removeSnapshot(id string, reread func() tea.Cmd) tea.Cmd {
	p.hub.Busy("Removing…")
	request := &curatorv1.SnapshotRequest{Profile: p.profile, Id: id}
	return tui.Call(p.hub, func() (*curatorv1.ChangeResponse, error) {
		return p.service.RemoveSnapshot(p.kit.Env.Ctx, request)
	}, func(response *curatorv1.ChangeResponse) tea.Cmd {
		return tea.Batch(reread(), p.hub.Done(response.GetMessage()))
	})
}

// Row of the page of a snapshot: a job on the snapshot, or a file that changed since with the folder of its skill
type snapRow struct {
	job    *job
	change *curatorv1.FileChange
	folder string
}

// The page of one snapshot: what changed since, skill by skill with the diff of each file, and putting every skill or one skill back as
// the snapshot holds it, or removing it. reread reads the list of snapshots again, nil when the page was opened from elsewhere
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
				if err == nil {
					snap, diff = found, changed
				}
				return nil
			}
		})
	}
	// Puts the folder of one skill back, or every skill for none, after a question, then reads everything the restore changed again
	restore := func(l *cards.List, folder string) {
		text := "Put every skill back as it was on " + render.When(snap.GetCreated().AsTime()) + "? Skills made since go."
		if folder != "" {
			text = "Put " + folder + " back as it was on " + render.When(snap.GetCreated().AsTime()) + "? A skill made there since goes."
		}
		l.Confirm(cards.Question{Text: text + " A snapshot of your skills as they are now is taken first, which takes this back.",
			Verb: "Put back"}, func() tea.Cmd {
			p.hub.Busy("Putting back…")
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
			{job: &job{title: "Put back", about: "Put every skill back as this snapshot holds it", verb: "put back",
				run: func(l *cards.List) tea.Cmd { restore(l, ""); return nil }}},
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
		// Files of each skill together, the skills by their folders, files of no skill last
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
		Title:   "Snapshot of " + id,
		Glyph:   t.Glyphs.Findings,
		Key:     Screen + ":snapshot:" + id,
		Context: cards.HubContext,
		Primary: "hub.use",
		Search:  "Search files",
		Intro: func() []string {
			if snap == nil {
				return nil
			}
			lines := []string{p.purpose(snap) + ", " + render.When(snap.GetCreated().AsTime()) + ". Holds " +
				strs.Count(int(snap.GetSkillFiles()), "skill") + " in " + render.Bytes(snap.GetBytes()) + "."}
			against := "your skills as they are now"
			if other := diff.GetAgainst(); other != "" {
				against = "the snapshot taken after it, " + other
			}
			changed := len(diff.GetChanges())
			if changed == 0 {
				return append(lines, render.Dim("Nothing changed between it and "+against+".", t))
			}
			return append(lines, render.Dim(strs.Count(changed, "file")+" of "+strs.Count(len(diff.GetSkills()), "skill")+
				" changed between it and "+against+". Enter on a file puts its skill back.", t))
		},
		Columns: []render.Column{{}, {Flex: 1}, {}},
		Rows: func() [][]string {
			shown = rows()
			cells := make([][]string, len(shown))
			for i, r := range shown {
				if r.job != nil {
					cells[i] = []string{r.job.title, r.job.about, ""}
					continue
				}
				cells[i] = []string{changeWord(r.change.GetKind(), t), r.change.GetPath(), render.Dim(lineCount(r.change.GetDiff()), t)}
			}
			return cells
		},
		Group: func(i int) string {
			switch r := shown[i]; {
			case r.job != nil:
				return "Snapshot"
			case r.folder != "":
				return r.folder
			}
			return "Other files"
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
			return []string{shown[i].job.about + "."}
		},
		Empty: func() string {
			if failure != nil {
				return tui.Reason(failure)
			}
			if loaded && snap == nil {
				return "That snapshot is no longer kept."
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
				return []wm.Hint{{Action: "hub.use", Label: "put back " + r.folder}}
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

// Folder of the skill a file belongs to among the folders of the skills that changed: the longest that holds it, empty for none
func skillOf(file string, folders []string) string {
	found := ""
	for _, folder := range folders {
		if strings.HasPrefix(file, folder+"/") && len(folder) > len(found) {
			found = folder
		}
	}
	return found
}

// What became of a file, as its row says it
func changeWord(kind string, t theme.Theme) string {
	switch kind {
	case "added":
		return render.Good("Added", t)
	case "removed":
		return render.Bad("Removed", t)
	}
	return render.Warm("Changed", t)
}

// How many lines a diff adds and takes out, as words; empty for a file that is not text. The names of the two copies come before its first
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

// Lines of what changed in a file, its diff in color with where each part starts said in words; the names of the two copies, before the
// first part, dim
func diffLines(change *curatorv1.FileChange, t theme.Theme) []string {
	said := []string{render.Heading(change.GetPath(), t)}
	text := strings.TrimRight(change.GetDiff(), "\n")
	if text == "" {
		said = append(said, render.Dim("Not text, so no change is shown.", t))
	}
	parts := false
	for line := range strings.SplitSeq(text, "\n") {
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
	var lines []string
	for _, line := range said {
		lines = append(lines, strings.Split(render.Wrap(line, diffWidth), "\n")...)
	}
	return lines
}

// Where a part of a unified diff starts in the newer copy, in words, from its @@ line; the line itself when it can't be read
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
