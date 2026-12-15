// Package app implements the Backups and Snapshots UI screens.
package app

import (
	"errors"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/backup"
	backupconfig "github.com/nickheyer/icebath/v2/internal/backup/config"
	backupv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/backup/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/backup/v1/backupv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

const (
	// Screen identifies the archives screen. It is also the page for the backup settings area
	Screen = "backups"
	// SnapshotsScreen identifies the quick snapshots screen
	SnapshotsScreen = "snapshots"
)

// atSnapshots is the Screen argument that opens the Snapshots view from settings search.
const atSnapshots = "snapshots"

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service, profiles := backupv1connect.NewBackupServiceClient(conn), profilev1connect.NewProfileServiceClient(conn)
	return []tui.Screen{{
		ID:    Screen,
		Group: tui.GroupApp,
		Order: 45,
		Title: "Backups",
		Short: "Create and restore backups",
		Slash: []string{"backups"},
		Area:  backupconfig.Key,
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			if strings.TrimSpace(argument) == atSnapshots {
				return kit.Open(SnapshotsScreen, "")
			}
			return (&archives{kit: kit, service: service, profiles: profiles}).open()
		},
		Pages: func(*tui.Kit, string) []tui.Page {
			return []tui.Page{{Title: "Snapshots", About: "Quick snapshots of settings, sessions and keys", Words: "snapshot restore undo",
				Argument: atSnapshots, Keys: []string{backupconfig.Snapshots, backupconfig.Largest}}}
		},
	}, {
		ID:    SnapshotsScreen,
		Group: tui.GroupApp,
		Order: 46,
		Title: "Snapshots",
		Short: "Quick snapshots of settings, sessions and keys",
		Slash: []string{"snapshots"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			return (&snapshots{kit: kit, service: service}).open()
		},
	}}
}

// restoring executes a backup or snapshot restore job.
type restoring struct {
	kit     *tui.Kit
	hub     *cards.Hub
	service backupv1connect.BackupServiceClient
	// title is the backup name displayed in the job title and confirmation prompts.
	title string
	// request holds the restore parameters accumulated from user prompts.
	request *backupv1.RestoreRequest
	// ended runs after the restore completes (for example, to refresh the list).
	ended func() tea.Cmd
}

// run executes the restore on a job page, prompting once for untrusted backups or active terminals.
func (r *restoring) run() tea.Cmd {
	var done *backupv1.Done
	return r.kit.Job(r.hub, "Restore "+r.title, func(out tui.Output) tui.Outcome {
		out.Status("Starting restore")
		stream, err := r.service.Restore(r.kit.Env.Ctx, r.request)
		if err != nil {
			return tui.Outcome{Err: err}
		}
		defer stream.Close()
		outcome := tui.Stream(stream.Receive, func(event *backupv1.Event, outcome *tui.Outcome) {
			told(out, event)
			if finished := event.GetDone(); finished != nil {
				done = finished
				restored(out, finished, outcome)
			}
		})
		if outcome.Err == nil && done == nil {
			outcome.Err = errors.New("Restore ended without a result.")
		}
		switch {
		case done == nil:
		case done.GetUntrusted():
			outcome.Next = &tui.Next{Label: "restore", Question: &cards.Question{Text: "Restore this untrusted backup?", Verb: "Restore"},
				Run: func() tea.Cmd {
					r.request.Trust = true
					return r.run()
				}}
		case done.GetWindows() > 0:
			outcome.Next = &tui.Next{Label: "restore", Question: &cards.Question{Text: "Restore while other terminals are active?", Verb: "Restore"},
				Run: func() tea.Cmd {
					r.request.Others = true
					return r.run()
				}}
		}
		return outcome
	}, func() tea.Cmd {
		if r.ended == nil {
			return nil
		}
		return r.ended()
	})
}

// told writes a restore progress event to the job output.
func told(out tui.Output, event *backupv1.Event) {
	switch kind := event.GetKind().(type) {
	case *backupv1.Event_Line:
		out.Line(kind.Line, tui.TonePlain)
	case *backupv1.Event_Progress:
		if total := kind.Progress.GetTotal(); total > 0 {
			out.Status(fmt.Sprintf("%s of %s", strs.Thousands(kind.Progress.GetDone()), strs.Count(int(total), "file")))
		}
	}
}

// restored renders the restore outcome summary on the job page.
func restored(out tui.Output, done *backupv1.Done, outcome *tui.Outcome) {
	switch {
	case done.GetUntrusted():
		for _, problem := range done.GetProblems() {
			out.Line(problem, tui.ToneWarn)
		}
		outcome.Note, outcome.Info = "Nothing restored.", true
		return
	case done.GetWindows() > 0:
		out.Line(fmt.Sprintf("This restore overwrites files used by %s. "+
			"Unsaved changes may be lost.", strs.Count(int(done.GetWindows()), "other terminal")), tui.ToneWarn)
		outcome.Note, outcome.Info = "Nothing restored.", true
		return
	}
	out.Line(fmt.Sprintf("Restored %s.", strs.Count(int(done.GetWritten()), "file")), tui.ToneGood)
	// Member names in these lines come from the backup, which an untrusted archive chooses, so they are drawn without control sequences.
	for _, fewer := range done.GetFewer() {
		out.Line(term.SanitizeDisplay(fewer), tui.ToneWarn)
	}
	for _, problem := range done.GetProblems() {
		out.Line(term.SanitizeDisplay(problem), tui.ToneBad)
		outcome.Problems = true
	}
	kept, relinked := backup.Relinked(done.GetKept())
	if kept > 0 {
		out.Line("Kept "+strs.Count(kept, "local file")+".", tui.ToneDim)
	}
	if relinked != "" {
		out.Line(relinked, tui.ToneWarn)
	}
	if parked := done.GetParked(); len(parked) > 0 {
		out.Line(backup.Staging(len(parked)), tui.ToneWarn)
		for _, one := range parked {
			out.Line("  "+term.SanitizeDisplay(backup.Staged(one.GetPath(), one.GetStaged(), one.GetReason())), tui.ToneWarn)
		}
		outcome.Problems = true
	}
	if undo := done.GetUndo(); undo != "" {
		out.Line("The overwritten files are saved in snapshot "+undo+". Restore it from Snapshots to undo this change.", tui.ToneDim)
		outcome.Made, outcome.MadeWhat = undo, "Snapshot"
	}
}
