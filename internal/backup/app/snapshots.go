package app

import (
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	backupv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/backup/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/backup/v1/backupv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// The list of quick snapshots: each with when and why it was taken, its label and size, then the rows that take one and remove the old
// ones
type snapshots struct {
	kit     *tui.Kit
	service backupv1connect.BackupServiceClient
	hub     *cards.Hub
	list    *cards.List
	listed  *backupv1.SnapshotsResponse
	loaded  bool
	err     error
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
			return []string{"A snapshot holds the settings, sessions and keys of every profile, quick to take and to write back."}
		},
		Rows: func() [][]string {
			var out [][]string
			for _, one := range s.snapshots() {
				out = append(out, s.cells(one))
			}
			if s.loaded && s.err == nil {
				out = append(out, []string{"Take a snapshot", "", "", render.Dim(t.Glyphs.Forward, t)},
					[]string{"Remove old ones", "", "", ""})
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
				return []string{"Take a snapshot of every profile now, under a label you give it."}
			}
			return []string{fmt.Sprintf("Keep the newest %d, as the settings say.", s.listed.GetKept())}
		},
		Empty: func() string { return tui.Waiting(s.loaded, s.err, "") },
		Free:  map[string]bool{"hub.add": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if s.at(i) == nil {
				return []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "hub.add", Label: "take one"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "restore"}, {Action: "hub.remove", Label: "remove"},
				{Action: "hub.add", Label: "take one"}}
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
				l.Confirm(cards.Question{Text: "Remove the snapshot " + one.GetId() + "?", Verb: "Remove", Deletes: true},
					func() tea.Cmd { return s.remove(one) })
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				s.hub.Busy("Reading the snapshots…")
				return s.load()
			},
		},
	})
	s.list.ToggleDetail()
	hub, cmd := s.kit.Show(SnapshotsScreen, s.list)
	s.hub = hub
	s.hub.Busy("Reading the snapshots…")
	return tea.Batch(cmd, s.load())
}

// The snapshots as last read
func (s *snapshots) snapshots() []*backupv1.Snapshot {
	return s.listed.GetSnapshots()
}

// Snapshot on row i, nil for the rows after the snapshots
func (s *snapshots) at(i int) *backupv1.Snapshot {
	if i < 0 || i >= len(s.snapshots()) {
		return nil
	}
	return s.snapshots()[i]
}

// Cells of a snapshot: when, why, its label, and how big
func (s *snapshots) cells(one *backupv1.Snapshot) []string {
	t := s.kit.Env.Theme
	if one.GetProblem() != "" {
		return []string{one.GetId(), "", "", render.Warm("Does not read", t)}
	}
	size := strs.Size(float64(one.GetBytes()))
	if len(one.GetFailed()) > 0 {
		size = render.Warm(size+", "+strs.Count(len(one.GetFailed()), "file")+" missing", t)
	}
	return []string{render.Relative(one.GetMade().AsTime()), render.Dim(snapshotReason(one.GetReason()), t), one.GetLabel(), size}
}

// Words of why a snapshot was taken
func snapshotReason(why string) string {
	if why == "snapshot" {
		return "By hand"
	}
	return reason(why)
}

// Lines under the list about a snapshot
func (s *snapshots) detail(one *backupv1.Snapshot) []string {
	t := s.kit.Env.Theme
	if one.GetProblem() != "" {
		return []string{one.GetId(), render.Warm(strs.Full(one.GetProblem()), t)}
	}
	parts := slices.Clone(one.GetProfiles())
	if one.GetShared() {
		parts = append(parts, "what they share")
	}
	lines := []string{one.GetId(), render.Dim(fmt.Sprintf("%s of %s, %s.", strs.Count(int(one.GetFiles()), "file"), strs.And(parts),
		strs.Size(float64(one.GetBytes()))), t)}
	if failed := one.GetFailed(); len(failed) > 0 {
		lines = append(lines, render.Warm("Could not be taken: "+strings.Join(failed[:min(3, len(failed))], "; "), t))
	}
	if skipped := one.GetSkipped(); len(skipped) > 0 {
		lines = append(lines, render.Dim("Left out for their size: "+strings.Join(skipped[:min(3, len(skipped))], ", "), t))
	}
	return lines
}

// Reads the snapshots again
func (s *snapshots) load() tea.Cmd {
	return tui.AsyncTo(s.hub, func() func() tea.Cmd {
		listed, err := s.service.Snapshots(s.kit.Env.Ctx, &backupv1.SnapshotsRequest{})
		return func() tea.Cmd {
			s.loaded, s.err = true, err
			if s.hub.Waiting() {
				s.hub.Quiet()
			}
			if err == nil {
				s.listed = listed
			} else if len(s.snapshots()) > 0 {
				return s.hub.Fail(tui.Reason(err))
			}
			s.list.Refresh()
			return nil
		}
	})
}

// Asks a label and takes a snapshot under it
func (s *snapshots) take() tea.Cmd {
	field := cards.Field{ID: "label", Label: "Label", Help: "A word or two that says what it is before, such as before trying a new model."}
	return s.kit.AskAny(s.hub, "Take a snapshot", field, "Take it", func(label string) tea.Cmd {
		s.hub.Busy("Taking a snapshot…")
		return tui.Call(s.hub, func() (*backupv1.SnapshotResponse, error) {
			return s.service.Snapshot(s.kit.Env.Ctx, &backupv1.SnapshotRequest{Label: label})
		}, func(taken *backupv1.SnapshotResponse) tea.Cmd {
			if taken.GetSnapshot() == nil {
				return tea.Batch(s.hub.Say("There was nothing to take a snapshot of.", cards.NoteInfo), s.load())
			}
			return tea.Batch(s.hub.Done("Took the snapshot "+taken.GetSnapshot().GetId()+"."), s.load())
		})
	})
}

// Asks what of the snapshot to write back, then restores it on a job page
func (s *snapshots) restore(one *backupv1.Snapshot) tea.Cmd {
	r := &restoring{kit: s.kit, hub: s.hub, service: s.service, title: one.GetId(), request: &backupv1.RestoreRequest{Snapshot: one.GetId()},
		ended: s.load}
	return pickParts(r, one.GetProfiles(), one.GetShared())
}

func (s *snapshots) remove(one *backupv1.Snapshot) tea.Cmd {
	s.hub.Busy("Removing the snapshot " + one.GetId() + "…")
	return tui.Call(s.hub, func() (*backupv1.RemoveSnapshotResponse, error) {
		return s.service.RemoveSnapshot(s.kit.Env.Ctx, &backupv1.RemoveSnapshotRequest{Id: one.GetId()})
	}, func(*backupv1.RemoveSnapshotResponse) tea.Cmd {
		return tea.Batch(s.hub.Done("Removed the snapshot "+one.GetId()+"."), s.load())
	})
}

// Removes the oldest snapshots past those the settings keep
func (s *snapshots) prune() tea.Cmd {
	s.hub.Busy("Removing old snapshots…")
	return tui.Call(s.hub, func() (*backupv1.PruneSnapshotsResponse, error) {
		return s.service.PruneSnapshots(s.kit.Env.Ctx, &backupv1.PruneSnapshotsRequest{})
	}, func(pruned *backupv1.PruneSnapshotsResponse) tea.Cmd {
		return tea.Batch(s.hub.Done("Removed "+strs.Count(int(pruned.GetRemoved()), "snapshot")+"."), s.load())
	})
}
