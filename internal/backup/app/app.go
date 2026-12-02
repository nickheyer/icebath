// Screens of the backups: Backups, the page of their settings area, with the archives, taking one, verifying, restoring and bringing one
// in from a file, and the check of every database; Snapshots, with the quick snapshots, taking, restoring and removing them
package app

import (
	"errors"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	backupconfig "github.com/nickheyer/icebath/v2/internal/backup/config"
	backupv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/backup/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/backup/v1/backupv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

const (
	// Screen of the archives, the page of the settings area of backups
	Screen = "backups"
	// Screen of the quick snapshots
	SnapshotsScreen = "snapshots"
)

// What the page of Backups is opened at to show the snapshots, as a search of Settings finds them
const atSnapshots = "snapshots"

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := backupv1connect.NewBackupServiceClient(conn)
	return []tui.Screen{{
		ID:    Screen,
		Group: tui.GroupApp,
		Order: 45,
		Title: "Backups",
		Short: "Back up every profile, and restore a backup",
		Slash: []string{"backups"},
		Area:  backupconfig.Key,
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			if strings.TrimSpace(argument) == atSnapshots {
				return kit.Open(SnapshotsScreen, "")
			}
			return (&archives{kit: kit, service: service}).open()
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

// What a restore asks of the backup it writes back: an archive by its path, or a snapshot by its id
type restoring struct {
	kit     *tui.Kit
	hub     *cards.Hub
	service backupv1connect.BackupServiceClient
	// Words the job page and its questions name the backup by
	title string
	// Request as the person settled it so far
	request *backupv1.RestoreRequest
	// Runs once a restore ended, such as to read a list again
	ended func() tea.Cmd
}

// Runs the restore on a job page: what it says as it goes, then how it ended. A backup another installation signed, or none signed, and
// windows working on its profiles each ask the person once, the restore running again with their word
func (r *restoring) run() tea.Cmd {
	var done *backupv1.Done
	return r.kit.Job(r.hub, "Restore "+r.title, func(out tui.Output) tui.Outcome {
		out.Status("Starting the restore")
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
			outcome.Err = errors.New("The restore stopped without saying how it went.")
		}
		switch {
		case done == nil:
		case done.GetUntrusted():
			outcome.Next = &tui.Next{Label: "restore", Question: &cards.Question{Text: "Restore it all the same?", Verb: "Restore"},
				Run: func() tea.Cmd {
					r.request.Trust = true
					return r.run()
				}}
		case done.GetWindows() > 0:
			outcome.Next = &tui.Next{Label: "restore", Question: &cards.Question{Text: "Restore while they work on it?", Verb: "Restore"},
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

// Says on the job page what an event of a long task tells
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

// Says on the job page how a restore ended
func restored(out tui.Output, done *backupv1.Done, outcome *tui.Outcome) {
	switch {
	case done.GetUntrusted():
		for _, problem := range done.GetProblems() {
			out.Line(problem, tui.ToneWarn)
		}
		outcome.Note, outcome.Info = "Nothing was restored yet.", true
		return
	case done.GetWindows() > 0:
		out.Line(fmt.Sprintf("%s work on what the restore writes over. They read the restored files as they go on, and what they hold "+
			"unsaved may be lost.", strs.Count(int(done.GetWindows()), "other window")), tui.ToneWarn)
		outcome.Note, outcome.Info = "Nothing was restored yet.", true
		return
	}
	out.Line(fmt.Sprintf("Restored %s.", strs.Count(int(done.GetWritten()), "file")), tui.ToneGood)
	for _, fewer := range done.GetFewer() {
		out.Line(fewer, tui.ToneWarn)
	}
	for _, problem := range done.GetProblems() {
		out.Line(problem, tui.ToneBad)
		outcome.Problems = true
	}
	if kept := len(done.GetKept()); kept > 0 {
		out.Line("Kept this computer's own of "+strs.Count(kept, "file")+", such as locks.", tui.ToneDim)
	}
	if undo := done.GetUndo(); undo != "" {
		out.Line("What it wrote over is in the snapshot "+undo+", which Snapshots restores.", tui.ToneDim)
		outcome.Made, outcome.MadeWhat = undo, "Snapshot"
	}
}

// Names of profiles typed as a person lists them, by commas or spaces
func listed(text string) []string {
	return strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == ' ' })
}
