package app

import (
	"fmt"
	"slices"

	tea "charm.land/bubbletea/v2"

	backupv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/backup/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/backup/v1/backupv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// snapshots renders the quick snapshots list and actions to create or prune snapshots.
type snapshots struct {
	kit     *tui.Kit
	service backupv1connect.BackupServiceClient
	hub     *cards.Hub
	list    *cards.List
	listed  *backupv1.SnapshotsResponse
	loaded  bool
	err     error
	// reading tracks the active busy indicator ID while loading snapshots.
	reading int
}

func (s *snapshots) open() tea.Cmd {
	t := s.kit.Env.Theme
	s.list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   "Snapshots",
		Glyph:   t.Glyphs.Record,
		Key:     SnapshotsScreen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: []render.Column{{}, {}, {Flex: 1}, {}},
		Intro: func() []string {
			return []string{"Snapshots save each profile's settings, sessions and keys for quick recovery."}
		},
		Rows: func() [][]string {
			var out [][]string
			for _, one := range s.snapshots() {
				out = append(out, s.cells(one))
			}
			if s.loaded && s.err == nil {
				out = append(out, []string{"Create snapshot", render.Dim(t.Glyphs.Forward, t), "", ""},
					[]string{"Prune", "", "", ""})
			}
			return out
		},
		Group: func(i int) string {
			if i < len(s.snapshots()) {
				return "Snapshots"
			}
			return ""
		},
		Detail: func(i int) []string {
			if one := s.at(i); one != nil {
				return s.detail(one)
			}
			if i == len(s.snapshots()) {
				return []string{"Save a named snapshot of all profiles."}
			}
			return []string{fmt.Sprintf("Keep the newest %d snapshots.", s.listed.GetKept())}
		},
		Facts: func(i int) []render.Fact {
			if one := s.at(i); one != nil {
				return s.facts(one)
			}
			return nil
		},
		Empty: func() string { return tui.Waiting(s.loaded, s.err, "") },
		Free:  map[string]bool{"hub.add": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if s.at(i) == nil {
				return []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "hub.add", Label: "create"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "restore"}, {Action: "hub.remove", Label: "remove"},
				{Action: "hub.add", Label: "create"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				if one := s.at(i); one != nil {
					return s.restore(one)
				}
				if i == len(s.snapshots()) {
					return s.take()
				}
				l.Confirm(cards.Question{Text: fmt.Sprintf("Keep only the newest %d?", s.listed.GetKept()), Verb: "Remove", Deletes: true},
					s.prune)
				return nil
			},
			"hub.add": func(*cards.List, int) tea.Cmd { return s.take() },
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				one := s.at(i)
				if one == nil {
					return nil
				}
				l.Confirm(cards.Question{Text: "Remove " + one.GetId() + "?", Verb: "Remove", Deletes: true},
					func() tea.Cmd { return s.remove(one) })
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				s.reading = s.hub.Busy("Loading snapshots...")
				return s.load()
			},
		},
	})
	s.list.ToggleDetail()
	hub, cmd := s.kit.Show(SnapshotsScreen, s.list)
	s.hub = hub
	s.reading = s.hub.Busy("Loading snapshots...")
	return tea.Batch(cmd, s.load())
}

// snapshots returns the currently loaded snapshot list.
func (s *snapshots) snapshots() []*backupv1.Snapshot {
	return s.listed.GetSnapshots()
}

// at returns the snapshot at row i, or nil for trailing action rows.
func (s *snapshots) at(i int) *backupv1.Snapshot {
	if i < 0 || i >= len(s.snapshots()) {
		return nil
	}
	return s.snapshots()[i]
}

// cells formats the table columns for a snapshot row: timestamp, reason, label, and size.
func (s *snapshots) cells(one *backupv1.Snapshot) []string {
	t := s.kit.Env.Theme
	if one.GetProblem() != "" {
		return []string{one.GetId(), "", "", render.Warm("Unreadable", t)}
	}
	size := strs.Size(float64(one.GetBytes()))
	if len(one.GetFailed()) > 0 {
		size = render.Warm(size+", "+strs.Count(len(one.GetFailed()), "file")+" missing", t)
	}
	return []string{strs.Relative(one.GetMade().AsTime()), render.Dim(snapshotReason(one.GetReason()), t), one.GetLabel(), size}
}

// snapshotReason returns the display label for a snapshot creation reason.
func snapshotReason(why string) string {
	if why == "snapshot" {
		return "Manual"
	}
	return reason(why)
}

// detail returns the detail text shown under an unreadable snapshot.
func (s *snapshots) detail(one *backupv1.Snapshot) []string {
	if one.GetProblem() != "" {
		return []string{render.Warm(strs.Full(one.GetProblem()), s.kit.Env.Theme)}
	}
	return nil
}

// facts returns metadata facts for the selected snapshot.
func (s *snapshots) facts(one *backupv1.Snapshot) []render.Fact {
	if one.GetProblem() != "" {
		return []render.Fact{{Label: "ID", Value: one.GetId()}}
	}
	parts := slices.Clone(one.GetProfiles())
	if one.GetShared() {
		parts = append(parts, "shared data")
	}
	return []render.Fact{
		{Label: "ID", Value: one.GetId()},
		{Label: "Contents", Value: strs.Capital(strs.And(parts))},
		{Label: "Files", Value: strs.Number(float64(one.GetFiles()))},
		{Label: "Size", Value: strs.Size(float64(one.GetBytes()))},
		{Label: "Not saved", Value: render.Warm(strs.And(one.GetFailed()), s.kit.Env.Theme)},
		{Label: "Too large", Value: strs.And(one.GetSkipped())},
	}
}

// load fetches the snapshot list asynchronously and clears the loading indicator.
func (s *snapshots) load() tea.Cmd {
	return tui.AsyncTo(s.hub, func() func() tea.Cmd {
		listed, err := s.service.Snapshots(s.kit.Env.Ctx, &backupv1.SnapshotsRequest{})
		return func() tea.Cmd {
			s.loaded, s.err = true, err
			s.hub.Over(s.reading)
			if err != nil {
				s.list.Refresh()
				return s.hub.Fail(lang.Reason(err))
			}
			s.listed = listed
			s.list.Refresh()
			return nil
		}
	})
}

// take prompts for an optional label and creates a new snapshot.
func (s *snapshots) take() tea.Cmd {
	field := cards.Field{ID: "label", Label: "Label"}
	return s.kit.AskAny(s.hub, "Create snapshot", field, "Create", func(label string) tea.Cmd {
		s.hub.Busy("Creating snapshot...")
		return tui.Call(s.hub, func() (*backupv1.SnapshotResponse, error) {
			return s.service.Snapshot(s.kit.Env.Ctx, &backupv1.SnapshotRequest{Label: label})
		}, func(taken *backupv1.SnapshotResponse) tea.Cmd {
			if taken.GetSnapshot() == nil {
				return tea.Batch(s.hub.Say("No data to snapshot.", cards.NoteInfo), s.load())
			}
			return tea.Batch(s.hub.Done("Created snapshot "+taken.GetSnapshot().GetId()+"."), s.load())
		})
	})
}

// restore prompts for snapshot parts to restore and starts the restore job.
func (s *snapshots) restore(one *backupv1.Snapshot) tea.Cmd {
	r := &restoring{kit: s.kit, hub: s.hub, service: s.service, title: one.GetId(), request: &backupv1.RestoreRequest{Snapshot: one.GetId()},
		ended: s.load}
	return pickParts(r, one.GetProfiles(), one.GetShared())
}

func (s *snapshots) remove(one *backupv1.Snapshot) tea.Cmd {
	s.hub.Busy("Removing snapshot " + one.GetId() + "...")
	return tui.Call(s.hub, func() (*backupv1.RemoveSnapshotResponse, error) {
		return s.service.RemoveSnapshot(s.kit.Env.Ctx, &backupv1.RemoveSnapshotRequest{Id: one.GetId()})
	}, func(*backupv1.RemoveSnapshotResponse) tea.Cmd {
		return tea.Batch(s.hub.Done("Removed snapshot "+one.GetId()+"."), s.load())
	})
}

// prune deletes snapshots beyond the configured retention limit.
func (s *snapshots) prune() tea.Cmd {
	s.hub.Busy("Removing old snapshots...")
	return tui.Call(s.hub, func() (*backupv1.PruneSnapshotsResponse, error) {
		return s.service.PruneSnapshots(s.kit.Env.Ctx, &backupv1.PruneSnapshotsRequest{})
	}, func(pruned *backupv1.PruneSnapshotsResponse) tea.Cmd {
		return tea.Batch(s.hub.Done("Removed "+strs.Count(int(pruned.GetRemoved()), "snapshot")+"."), s.load())
	})
}
