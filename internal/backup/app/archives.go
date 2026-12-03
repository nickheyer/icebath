package app

import (
	"errors"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/app/known"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	backupv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/backup/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/backup/v1/backupv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Rows of the list of archives after the archives
const (
	rowTake = iota
	rowImport
	rowCheck
	rowSnapshots
	rows
)

// The list of archives: each with when and why it was taken, its size and who signed it, then the rows that take one, bring one in from a
// file, check the databases and open the snapshots
type archives struct {
	kit      *tui.Kit
	service  backupv1connect.BackupServiceClient
	profiles profilev1connect.ProfileServiceClient
	hub      *cards.Hub
	list     *cards.List
	listed   *backupv1.ArchivesResponse
	loaded   bool
	err      error
}

func (a *archives) open() tea.Cmd {
	t := a.kit.Env.Theme
	a.list = cards.NewList(a.kit.Env, cards.ListSpec{
		Title:   "Backups",
		Glyph:   t.Glyphs.Record,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: []render.Column{{}, {}, {}, {}},
		Intro: func() []string {
			if a.listed == nil {
				return nil
			}
			return []string{"Archives in " + fsx.Tilde(a.listed.GetFolder()) + ". " + a.schedule()}
		},
		Rows: func() [][]string {
			var out [][]string
			for _, one := range a.archives() {
				out = append(out, a.cells(one))
			}
			if a.loaded && a.err == nil {
				out = append(out, []string{"Take a backup", "", "", render.Dim(t.Glyphs.Forward, t)},
					[]string{"Restore from a file", "", "", render.Dim(t.Glyphs.Forward, t)},
					[]string{"Check the databases", "", "", ""}, []string{"Snapshots", "", "", render.Dim(t.Glyphs.Forward, t)})
			}
			return out
		},
		Group: func(i int) string {
			if i < len(a.archives()) {
				return "Archives"
			}
			return ""
		},
		Detail: func(i int) []string {
			if one := a.at(i); one != nil {
				return a.detail(one)
			}
			return []string{map[int]string{rowTake: "Back up every profile, or some, into one signed archive.",
				rowImport:    "Write back an archive from anywhere on this computer, of this installation or another.",
				rowCheck:     "Check every database the features keep, and restore a damaged one from a snapshot.",
				rowSnapshots: "Quick snapshots of settings, sessions and keys, taken on a schedule and before updates and restores."}[a.extra(i)]}
		},
		Empty: func() string { return tui.Waiting(a.loaded, a.err, "") },
		Free:  map[string]bool{"hub.add": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if a.at(i) == nil {
				return []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "hub.add", Label: "take one"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "restore or verify"}, {Action: "hub.remove", Label: "remove"},
				{Action: "hub.add", Label: "take one"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if one := a.at(i); one != nil {
					return a.menu(one)
				}
				switch a.extra(i) {
				case rowTake:
					return a.take()
				case rowImport:
					return a.bring()
				case rowCheck:
					return a.check(false)
				}
				return a.kit.Open(SnapshotsScreen, "")
			},
			"hub.add": func(*cards.List, int) tea.Cmd { return a.take() },
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				one := a.at(i)
				if one == nil {
					return nil
				}
				l.Confirm(cards.Question{Text: "Remove " + one.GetName() + "?", Verb: "Remove", Deletes: true},
					func() tea.Cmd { return a.remove(one) })
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				a.hub.Busy("Reading the archives...")
				return a.load()
			},
		},
	})
	a.list.ToggleDetail()
	hub, cmd := a.kit.Show(Screen, a.list)
	a.hub = hub
	a.hub.Busy("Reading the archives...")
	return tea.Batch(cmd, a.load())
}

// The archives as last read
func (a *archives) archives() []*backupv1.Archive {
	return a.listed.GetArchives()
}

// Archive on row i, nil for the rows after the archives
func (a *archives) at(i int) *backupv1.Archive {
	if i < 0 || i >= len(a.archives()) {
		return nil
	}
	return a.archives()[i]
}

// Which row after the archives row i is
func (a *archives) extra(i int) int {
	return min(max(i-len(a.archives()), 0), rows-1)
}

// A sentence of how the schedule stands
func (a *archives) schedule() string {
	switch a.listed.GetSchedule() {
	case "off":
		return "Nothing is taken on a schedule."
	case "full":
		return "A full backup is taken on a schedule" + a.next()
	}
	return "A snapshot is taken on a schedule" + a.next()
}

// When the schedule takes its next one, as the end of a sentence
func (a *archives) next() string {
	text := "."
	if next := a.listed.GetNext(); next != nil {
		text = ", next " + render.Relative(next.AsTime()) + "."
	}
	if last := a.listed.GetLast(); last != nil && last.GetFailure() != "" {
		text += " The last one failed: " + last.GetFailure()
	}
	return text
}

// Words of why an archive was taken
func reason(why string) string {
	switch why {
	case "schedule":
		return "On the schedule"
	case "update":
		return "Before an update"
	case "restore":
		return "Before a restore"
	}
	return "By hand"
}

// Words of who signed a backup, and how they look
func (a *archives) signer(signer string) string {
	t := a.kit.Env.Theme
	switch signer {
	case "own":
		return render.Good("Signed here", t)
	case "trusted":
		return render.Good("Signed by a trusted key", t)
	case "other":
		return render.Warm("Signed elsewhere", t)
	case "forged":
		return render.Warm("Signature broken", t)
	}
	return render.Warm("Not signed", t)
}

// Cells of an archive: when, why, how big, and who signed it
func (a *archives) cells(one *backupv1.Archive) []string {
	t := a.kit.Env.Theme
	if one.GetProblem() != "" {
		return []string{one.GetName(), "", "", render.Warm("Does not read", t)}
	}
	return []string{render.Relative(one.GetMade().AsTime()), render.Dim(reason(one.GetReason()), t), strs.Size(float64(one.GetSize())),
		a.signer(one.GetSigner())}
}

// Lines under the list about an archive
func (a *archives) detail(one *backupv1.Archive) []string {
	t := a.kit.Env.Theme
	if one.GetProblem() != "" {
		return []string{fsx.Tilde(one.GetPath()), render.Warm(strs.Full(one.GetProblem()), t)}
	}
	what := strs.And(one.GetProfiles())
	if one.GetShared() {
		what += ", and what every profile shares"
	}
	lines := []string{fsx.Tilde(one.GetPath()), render.Dim(fmt.Sprintf("%s, %s before compression, of %s.", strs.Count(int(one.GetFiles()),
		"file"), strs.Size(float64(one.GetBytes())), what), t)}
	if !one.GetSecrets() {
		lines = append(lines, render.Dim("It holds no keys or passwords.", t))
	}
	if left := one.GetLeft(); len(left) > 0 {
		lines = append(lines, render.Dim("Left out: "+strs.And(left)+".", t))
	}
	if failed := one.GetFailed(); len(failed) > 0 {
		lines = append(lines, render.Warm(strs.Count(len(failed), "file")+" could not be taken: "+strings.Join(failed[:min(3, len(failed))], "; "),
			t))
	}
	if one.GetVersion() != "" {
		lines = append(lines, render.Dim("Taken by icebath "+one.GetVersion()+" on "+one.GetHost()+".", t))
	}
	return lines
}

// Reads the archives again
func (a *archives) load() tea.Cmd {
	return tui.AsyncTo(a.hub, func() func() tea.Cmd {
		listed, err := a.service.Archives(a.kit.Env.Ctx, &backupv1.ArchivesRequest{})
		return func() tea.Cmd {
			a.loaded, a.err = true, err
			if a.hub.Waiting() {
				a.hub.Quiet()
			}
			if err == nil {
				a.listed = listed
			} else if len(a.archives()) > 0 {
				return a.hub.Fail(tui.Reason(err))
			}
			a.list.Refresh()
			return nil
		}
	})
}

// What can be done with an archive: restore it, verify it or remove it
func (a *archives) menu(one *backupv1.Archive) tea.Cmd {
	choices := []tui.Choice{{ID: "restore", Title: "Restore", Detail: "Write it back, all of it or the profiles you pick"},
		{ID: "verify", Title: "Verify", Detail: "Check who signed it and every file it holds"},
		{ID: "remove", Title: "Remove", Detail: "Delete the archive"}}
	return a.kit.Pick(a.hub, one.GetName(), "Choose", choices, "", func(choice tui.Choice) tea.Cmd {
		switch choice.ID {
		case "restore":
			return a.restore(one.GetPath(), one.GetName(), one.GetProfiles(), one.GetShared())
		case "verify":
			return a.verify(one)
		}
		a.list.Confirm(cards.Question{Text: "Remove " + one.GetName() + "?", Verb: "Remove", Deletes: true},
			func() tea.Cmd { return a.remove(one) })
		return nil
	})
}

// Asks what of the backup to write back, then runs the restore: everything it holds, one profile under its name or another, or only what
// every profile shares
func (a *archives) restore(path, title string, profiles []string, shared bool) tea.Cmd {
	r := &restoring{kit: a.kit, hub: a.hub, service: a.service, title: title, request: &backupv1.RestoreRequest{Path: path},
		ended: a.load}
	return pickParts(r, profiles, shared)
}

// Asks the parts of a backup a restore writes back, the name of one profile written back under another, and the person's word
func pickParts(r *restoring, profiles []string, shared bool) tea.Cmd {
	choices := []tui.Choice{{ID: "", Title: "Everything", Detail: "Every profile it holds and what they share"}}
	for _, name := range profiles {
		choices = append(choices, tui.Choice{ID: "profile:" + name, Title: name, Detail: "This profile alone", Group: "One profile"})
	}
	if shared {
		choices = append(choices, tui.Choice{ID: "shared", Title: "What they share", Detail: "Settings and stores every profile shares",
			Group: "One part"})
	}
	return r.kit.Pick(r.hub, "Restore "+r.title, "Next", choices, "", func(choice tui.Choice) tea.Cmd {
		switch name, one := strings.CutPrefix(choice.ID, "profile:"); {
		case one:
			r.request.Profiles, r.request.Alone = []string{name}, true
			field := cards.Field{ID: "as", Label: "Name", Value: name, Help: "The profile is written back under this name, a new one or " +
				"the one of that name.", Required: true}
			return r.kit.Ask(r.hub, "Restore "+name+" as", field, "Next", func(text string) tea.Cmd {
				if text != name {
					r.request.As = text
				}
				return confirm(r, "Write "+name+" back as "+text+"?")
			})
		case choice.ID == "shared":
			r.request.Common = true
			return confirm(r, "Write back what every profile shares?")
		}
		return confirm(r, "Write back everything "+r.title+" holds?")
	})
}

// Asks the person's word before the restore writes over what icebath keeps
func confirm(r *restoring, question string) tea.Cmd {
	return r.kit.Pick(r.hub, question, "Restore", []tui.Choice{
		{ID: "yes", Title: "Restore", Detail: "A snapshot of what it writes over is taken first, which undoes it"},
		{ID: "no", Title: "Not now", Detail: "Nothing changes"}}, "", func(choice tui.Choice) tea.Cmd {
		if choice.ID != "yes" {
			return nil
		}
		return r.run()
	})
}

// Asks the file of an archive from anywhere on this computer, then what of it to write back
func (a *archives) bring() tea.Cmd {
	field := cards.Field{ID: "file", Label: "Archive", Path: cards.PathFile, Required: true}
	return a.kit.Ask(a.hub, "Restore from a file", field, "Next", func(text string) tea.Cmd {
		a.hub.Busy("Reading the archive...")
		return tui.Call(a.hub, func() (*backupv1.Done, error) {
			return verified(a.kit, a.service, &backupv1.VerifyRequest{Path: text})
		}, func(done *backupv1.Done) tea.Cmd {
			a.hub.Quiet()
			if len(done.GetProblems()) > 0 && done.GetSigner() != "other" && done.GetSigner() != "unsigned" {
				return a.hub.Fail("The archive is damaged: " + strings.Join(done.GetProblems()[:min(3, len(done.GetProblems()))], " "))
			}
			one := done.GetArchive()
			return a.restore(one.GetPath(), one.GetName(), one.GetProfiles(), one.GetShared())
		})
	})
}

// What a verification found, read whole off the UI loop
func verified(kit *tui.Kit, service backupv1connect.BackupServiceClient, request *backupv1.VerifyRequest) (*backupv1.Done, error) {
	stream, err := service.Verify(kit.Env.Ctx, request)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	var done *backupv1.Done
	outcome := tui.Stream(stream.Receive, func(event *backupv1.Event, _ *tui.Outcome) {
		if finished := event.GetDone(); finished != nil {
			done = finished
		}
	})
	if outcome.Err != nil {
		return nil, outcome.Err
	}
	if done == nil {
		return nil, errors.New("The check stopped without saying how it went.")
	}
	return done, nil
}

// take asks what a backup has and where it goes, then takes it on a job page.
// The profiles are picked from this installation's profiles, read off the UI loop first.
func (a *archives) take() tea.Cmd {
	a.hub.Busy("Reading the profiles...")
	return tui.Async(func() func() tea.Cmd {
		choices := known.Profiles(a.kit.Env.Ctx, a.profiles)
		return func() tea.Cmd {
			a.hub.Quiet()
			var form *cards.Form
			form = cards.NewForm(a.kit.Env, cards.FormSpec{
				Title: "Take a backup",
				Fields: []cards.Field{
					{ID: "profiles", Label: "Profiles", Kind: cards.FieldList, Choices: choices, Adding: "Add a profile",
						Help: "Every profile when none is picked."},
					{ID: "alone", Label: "Skip shared parts", Kind: cards.FieldBool, Value: "false",
						Help: "For a profile to bring into another installation."},
					{ID: "bare", Label: "Skip secrets", Kind: cards.FieldBool, Value: "false",
						Help: "So the archive can be handed on safely."},
					{ID: "file", Label: "File", Path: cards.PathFile, More: true},
				},
				Submit: "Take it",
				Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
					request := &backupv1.CreateRequest{Profiles: cards.ItemsOf(values["profiles"]), Alone: values["alone"] == "true",
						Bare: values["bare"] == "true", Output: strings.TrimSpace(values["file"])}
					return tea.Batch(a.hub.Finish(form), a.create(request))
				},
			})
			return a.hub.Push(form)
		}
	})
}

// Takes the backup on a job page, the archive's path the last line
func (a *archives) create(request *backupv1.CreateRequest) tea.Cmd {
	return a.kit.Job(a.hub, "Take a backup", func(out tui.Output) tui.Outcome {
		out.Status("Starting the backup")
		stream, err := a.service.Create(a.kit.Env.Ctx, request)
		if err != nil {
			return tui.Outcome{Err: err}
		}
		defer stream.Close()
		var done *backupv1.Done
		outcome := tui.Stream(stream.Receive, func(event *backupv1.Event, outcome *tui.Outcome) {
			told(out, event)
			if done = event.GetDone(); done == nil {
				return
			}
			one := done.GetArchive()
			out.Line(fmt.Sprintf("Saved %s of %s, %s.", strs.Count(int(one.GetFiles()), "file"), strs.And(one.GetProfiles()),
				strs.Size(float64(one.GetSize()))), tui.ToneGood)
			for _, problem := range done.GetProblems() {
				out.Line(problem, tui.ToneBad)
				outcome.Problems = true
			}
			if pruned := len(done.GetPruned()); pruned > 0 {
				out.Line("Removed "+strs.Count(pruned, "older archive")+" past those kept.", tui.ToneDim)
			}
			outcome.Made, outcome.MadeWhat = fsx.Tilde(one.GetPath()), "Archive"
		})
		if outcome.Err == nil && done == nil {
			outcome.Err = errors.New("The backup stopped without saying how it went.")
		}
		return outcome
	}, a.load)
}

// Verifies the archive on a job page
func (a *archives) verify(one *backupv1.Archive) tea.Cmd {
	return a.kit.Job(a.hub, "Verify "+one.GetName(), func(out tui.Output) tui.Outcome {
		out.Status("Reading the archive")
		stream, err := a.service.Verify(a.kit.Env.Ctx, &backupv1.VerifyRequest{Path: one.GetPath()})
		if err != nil {
			return tui.Outcome{Err: err}
		}
		defer stream.Close()
		return tui.Stream(stream.Receive, func(event *backupv1.Event, outcome *tui.Outcome) {
			told(out, event)
			done := event.GetDone()
			if done == nil {
				return
			}
			out.Line(strs.Capital(signerWords(done.GetSigner()))+".", tone(done.GetSigner()))
			if len(done.GetProblems()) == 0 {
				out.Line(fmt.Sprintf("Each of its %s is as it was taken.", strs.Count(int(one.GetFiles()), "file")), tui.ToneGood)
				return
			}
			for _, problem := range done.GetProblems() {
				out.Line(problem, tui.ToneBad)
			}
			outcome.Problems = true
		})
	}, a.load)
}

// Words of who signed a backup in a sentence
func signerWords(signer string) string {
	switch signer {
	case "own":
		return "signed by this installation"
	case "trusted":
		return "signed by a trusted installation"
	case "other":
		return "signed by another installation"
	case "forged":
		return "its signature does not hold"
	}
	return "not signed"
}

// Tone of a line about who signed a backup
func tone(signer string) tui.Tone {
	if signer == "own" || signer == "trusted" {
		return tui.ToneGood
	}
	return tui.ToneWarn
}

func (a *archives) remove(one *backupv1.Archive) tea.Cmd {
	a.hub.Busy("Removing " + one.GetName() + "...")
	return tui.Call(a.hub, func() (*backupv1.RemoveResponse, error) {
		return a.service.Remove(a.kit.Env.Ctx, &backupv1.RemoveRequest{Path: one.GetPath()})
	}, func(*backupv1.RemoveResponse) tea.Cmd {
		return tea.Batch(a.hub.Done("Removed "+one.GetName()+"."), a.load())
	})
}

// Checks every database on a job page; damaged ones are offered a repair from the snapshots
func (a *archives) check(mend bool) tea.Cmd {
	title := "Check the databases"
	if mend {
		title = "Repair the databases"
	}
	return a.kit.Job(a.hub, title, func(out tui.Output) tui.Outcome {
		out.Status("Checking every database")
		stream, err := a.service.Check(a.kit.Env.Ctx, &backupv1.CheckRequest{Mend: mend})
		if err != nil {
			return tui.Outcome{Err: err}
		}
		defer stream.Close()
		return tui.Stream(stream.Receive, func(event *backupv1.Event, outcome *tui.Outcome) {
			told(out, event)
			done := event.GetDone()
			if done == nil {
				return
			}
			if len(done.GetDamage()) == 0 {
				out.Line("Every database the features keep is whole.", tui.ToneGood)
				return
			}
			outcome.Problems = true
			for _, d := range done.GetDamage() {
				switch {
				case d.GetRestored() != "":
					out.Line(fmt.Sprintf("%s was damaged and is restored from the snapshot %s.", d.GetTitle(), d.GetRestored()), tui.ToneGood)
				case d.GetFailure() != "":
					out.Line(fmt.Sprintf("%s is damaged and could not be restored: %s", d.GetTitle(), d.GetFailure()), tui.ToneBad)
				case d.GetCopy() != "":
					out.Line(fmt.Sprintf("%s (%s) is damaged: %s The snapshot %s holds a good copy.", d.GetTitle(), fsx.Tilde(d.GetPath()),
						d.GetProblem(), d.GetCopy()), tui.ToneBad)
				default:
					out.Line(fmt.Sprintf("%s (%s) is damaged: %s No snapshot holds a good copy.", d.GetTitle(), fsx.Tilde(d.GetPath()),
						d.GetProblem()), tui.ToneBad)
				}
			}
			if !mend {
				outcome.Next = &tui.Next{Label: "repair", Run: func() tea.Cmd { return a.check(true) }}
			}
		})
	}, nil)
}
