package app

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/app/known"
	backupv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/backup/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/backup/v1/backupv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// The archive list shows these rows after the archives: create a backup, restore a file, check the databases and open the snapshots.
// rows is the number of these rows.
const (
	rowTake = iota
	rowImport
	rowCheck
	rowSnapshots
	rows
)

// archives is the archive list: each archive's creation time, reason, size and signer, then the rows that take a new archive, import an
// archive from a file, check the databases and open the snapshots.
type archives struct {
	kit      *tui.Kit
	service  backupv1connect.BackupServiceClient
	profiles profilev1connect.ProfileServiceClient
	hub      *cards.Hub
	list     *cards.List
	listed   *backupv1.ArchivesResponse
	loaded   bool
	err      error
	// reading is the number of the busy note that shows while the archives are read
	reading int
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
		Rows: func() [][]string {
			var out [][]string
			for _, one := range a.archives() {
				out = append(out, a.cells(one))
			}
			if a.loaded && a.err == nil {
				opens := render.Dim(t.Glyphs.Forward, t)
				out = append(out, []string{"Create backup", opens, "", ""}, []string{"Restore file", opens, "", ""},
					[]string{"Check databases", "", "", ""}, []string{"Snapshots", opens, "", ""})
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
			return []string{map[int]string{rowTake: "Save selected profiles in a signed archive.",
				rowImport:    "Restore a local archive from this or another installation.",
				rowCheck:     "Check all databases and restore any that are damaged from snapshots.",
				rowSnapshots: "Quick snapshots of settings, sessions and keys, taken on a schedule and before updates and restores."}[a.extra(i)]}
		},
		Facts: func(i int) []render.Fact {
			if one := a.at(i); one != nil {
				return a.facts(one)
			}
			if a.extra(i) == rowTake {
				return a.scheduleFacts()
			}
			return nil
		},
		Empty: func() string { return tui.Waiting(a.loaded, a.err, "") },
		Free:  map[string]bool{"hub.add": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if a.at(i) == nil {
				return []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "hub.add", Label: "create"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "hub.remove", Label: "remove"},
				{Action: "hub.add", Label: "create"}}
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
				a.reading = a.hub.Busy("Reading the archives...")
				return a.load()
			},
		},
	})
	a.list.ToggleDetail()
	hub, cmd := a.kit.Show(Screen, a.list)
	a.hub = hub
	a.reading = a.hub.Busy("Reading the archives...")
	return tea.Batch(cmd, a.load())
}

// The archives as last read
func (a *archives) archives() []*backupv1.Archive {
	return a.listed.GetArchives()
}

// at returns the archive on row i, or nil when row i comes after the archives.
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

// scheduleFacts returns the labeled values about where archives are saved and the backup schedule, which the create row shows under the
// list: the folder, what the schedule takes, when it takes the next one, and why the last scheduled one failed.
func (a *archives) scheduleFacts() []render.Fact {
	kind := "Snapshots"
	switch a.listed.GetSchedule() {
	case "off":
		kind = "Off"
	case "full":
		kind = "Full backups"
	}
	next, failed := "", ""
	if at := a.listed.GetNext(); at != nil && kind != "Off" {
		next = strs.Relative(at.AsTime())
	}
	if last := a.listed.GetLast(); last != nil && last.GetFailure() != "" {
		failed = render.Warm(strs.Full(last.GetFailure()), a.kit.Env.Theme)
	}
	return []render.Fact{{Label: "Folder", Value: filepath.Clean(a.listed.GetFolder())}, {Label: "Schedule", Value: kind},
		{Label: "Next", Value: next}, {Label: "Last failure", Value: failed}}
}

// reason returns the label for the cause of a backup: scheduled, before an update, before a restore, or manual.
func reason(why string) string {
	switch why {
	case "schedule":
		return "Scheduled"
	case "update":
		return "Before an update"
	case "restore":
		return "Before a restore"
	}
	return "Manual"
}

// signer returns the styled label that says who signed a backup: good for this installation or a trusted key, warm for any other signer.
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
		return render.Warm("Invalid signature", t)
	}
	return render.Warm("Not signed", t)
}

// cells returns an archive's row cells: when, why, its size, and who signed it.
func (a *archives) cells(one *backupv1.Archive) []string {
	t := a.kit.Env.Theme
	if one.GetProblem() != "" {
		return []string{one.GetName(), "", "", render.Warm("Unreadable", t)}
	}
	return []string{strs.Relative(one.GetMade().AsTime()), render.Dim(reason(one.GetReason()), t), strs.Size(float64(one.GetSize())),
		a.signer(one.GetSigner())}
}

// detail returns the line under the list about an archive: why it can't be read, when it can't.
func (a *archives) detail(one *backupv1.Archive) []string {
	if one.GetProblem() != "" {
		return []string{render.Warm(strs.Full(one.GetProblem()), a.kit.Env.Theme)}
	}
	return nil
}

// facts returns an archive's labeled values under the list: its path, contents, file count, size before compression, whether it has
// keys, what it left out, and the icebath and computer that made it.
func (a *archives) facts(one *backupv1.Archive) []render.Fact {
	path := render.Fact{Label: "Path", Value: filepath.Clean(one.GetPath())}
	if one.GetProblem() != "" {
		return []render.Fact{path}
	}
	parts := slices.Clone(one.GetProfiles())
	if one.GetShared() {
		parts = append(parts, "shared data")
	}
	secrets := "Included"
	if !one.GetSecrets() {
		secrets = "Not included"
	}
	return []render.Fact{
		path,
		{Label: "Contents", Value: strs.Capital(strs.And(parts))},
		{Label: "Files", Value: strs.Number(float64(one.GetFiles()))},
		{Label: "Size", Value: strs.Size(float64(one.GetBytes())) + " before compression"},
		{Label: "Keys", Value: secrets},
		{Label: "Left out", Value: strs.Capital(strs.And(one.GetLeft()))},
		{Label: "Not saved", Value: render.Warm(strs.And(one.GetFailed()), a.kit.Env.Theme)},
		{Label: "Host", Value: one.GetHost()},
	}
}

// load reads the archives again and ends the reading's busy note. A failed read raises a toast with the reason.
func (a *archives) load() tea.Cmd {
	return tui.AsyncTo(a.hub, func() func() tea.Cmd {
		listed, err := a.service.Archives(a.kit.Env.Ctx, &backupv1.ArchivesRequest{})
		return func() tea.Cmd {
			a.loaded, a.err = true, err
			a.hub.Over(a.reading)
			if err != nil {
				a.list.Refresh()
				return a.hub.Fail(lang.Reason(err))
			}
			a.listed = listed
			a.list.Refresh()
			return nil
		}
	})
}

// What can be done with an archive: restore it, verify it or remove it
func (a *archives) menu(one *backupv1.Archive) tea.Cmd {
	choices := []tui.Choice{{ID: "restore", Title: "Restore", Detail: "Restore all or selected profiles"},
		{ID: "verify", Title: "Verify", Detail: "Verify the signature and all files"},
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

// restore asks which backup parts to write back, then runs the restore: everything in the backup, one profile under its own name or a new
// name, or only the data that every profile shares.
func (a *archives) restore(path, title string, profiles []string, shared bool) tea.Cmd {
	r := &restoring{kit: a.kit, hub: a.hub, service: a.service, title: title, request: &backupv1.RestoreRequest{Path: path},
		ended: a.load}
	return pickParts(r, profiles, shared)
}

// pickParts asks which backup parts the restore writes back, a new name when a single profile is restored, and then the user's go-ahead.
func pickParts(r *restoring, profiles []string, shared bool) tea.Cmd {
	choices := []tui.Choice{{ID: "", Title: "Everything", Detail: "All profiles and shared data"}}
	for _, name := range profiles {
		choices = append(choices, tui.Choice{ID: "profile:" + name, Title: name, Detail: "This profile alone", Group: "One profile"})
	}
	if shared {
		choices = append(choices, tui.Choice{ID: "shared", Title: "Shared data", Detail: "Settings and data shared by all profiles",
			Group: "One part"})
	}
	return r.kit.Pick(r.hub, "Restore "+r.title, "Next", choices, "", func(choice tui.Choice) tea.Cmd {
		switch name, one := strings.CutPrefix(choice.ID, "profile:"); {
		case one:
			r.request.Profiles, r.request.Alone = []string{name}, true
			field := cards.Field{ID: "as", Label: "Name", Value: name, Help: "Restore under this name. An existing profile with " +
				"this name will be overwritten.", Required: true}
			return r.kit.Ask(r.hub, "Restore "+name+" as", field, "Next", func(text string) tea.Cmd {
				if text != name {
					r.request.As = text
				}
				return confirm(r, "Write "+name+" back as "+text+"?")
			})
		case choice.ID == "shared":
			r.request.Common = true
			return confirm(r, "Restore shared data?")
		}
		return confirm(r, "Restore everything in "+r.title+"?")
	})
}

// Asks the user's word before the restore writes over what icebath keeps
func confirm(r *restoring, question string) tea.Cmd {
	return r.kit.Pick(r.hub, question, "Restore", []tui.Choice{
		{ID: "yes", Title: "Restore", Detail: "Creates a snapshot first so you can undo the restore"},
		{ID: "no", Title: "Not now", Detail: "Nothing changes"}}, "", func(choice tui.Choice) tea.Cmd {
		if choice.ID != "yes" {
			return nil
		}
		return r.run()
	})
}

// bring asks for an archive file from anywhere on this computer, then which parts of it to restore.
func (a *archives) bring() tea.Cmd {
	field := cards.Field{ID: "file", Label: "Archive", Path: cards.PathFile, Required: true}
	return a.kit.Ask(a.hub, "Restore file", field, "Next", func(text string) tea.Cmd {
		note := a.hub.Busy("Reading the archive...")
		return tui.Call(a.hub, func() (*backupv1.Done, error) {
			return verified(a.kit, a.service, &backupv1.VerifyRequest{Path: text})
		}, func(done *backupv1.Done) tea.Cmd {
			a.hub.Over(note)
			if len(done.GetProblems()) > 0 && done.GetSigner() != "other" && done.GetSigner() != "unsigned" {
				return a.hub.Fail("The archive is damaged: " + strings.Join(done.GetProblems(), " "))
			}
			one := done.GetArchive()
			return a.restore(one.GetPath(), one.GetName(), one.GetProfiles(), one.GetShared())
		})
	})
}

// verified runs a verification off the UI loop, reads its event stream to the end and returns the final result.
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
		return nil, errors.New("The check ended without a result.")
	}
	return done, nil
}

// take asks what a backup has and where it goes, then takes it on a job page.
// The profiles are picked from this installation's profiles, read off the UI loop first.
func (a *archives) take() tea.Cmd {
	note := a.hub.Busy("Reading the profiles...")
	return tui.Async(func() func() tea.Cmd {
		choices := known.Profiles(a.kit.Env.Ctx, a.profiles)
		return func() tea.Cmd {
			a.hub.Over(note)
			var form *cards.Form
			form = cards.NewForm(a.kit.Env, cards.FormSpec{
				Title: "Create backup",
				Fields: []cards.Field{
					{ID: "profiles", Label: "Profiles", Kind: cards.FieldList, Choices: choices, Adding: "Add a profile",
						Help: "Leave empty to include all profiles."},
					{ID: "alone", Label: "Skip shared parts", Kind: cards.FieldBool, Value: "false",
						Help: "Exclude shared data when moving a profile to another installation."},
					{ID: "bare", Label: "Skip secrets", Kind: cards.FieldBool, Value: "false",
						Help: "Exclude keys and passwords before sharing the archive."},
					{ID: "file", Label: "File", Path: cards.PathFile, More: true},
				},
				Submit: "Create",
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

// create takes the backup on a job page and reports the archive path when the backup ends.
func (a *archives) create(request *backupv1.CreateRequest) tea.Cmd {
	return a.kit.Job(a.hub, "Create backup", func(out tui.Output) tui.Outcome {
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
			out.Line(fmt.Sprintf("Saved %s from %s, %s.", strs.Count(int(one.GetFiles()), "file"), strs.And(one.GetProfiles()),
				strs.Size(float64(one.GetSize()))), tui.ToneGood)
			for _, problem := range done.GetProblems() {
				out.Line(problem, tui.ToneBad)
				outcome.Problems = true
			}
			if pruned := len(done.GetPruned()); pruned > 0 {
				out.Line("Removed "+strs.Count(pruned, "older archive")+" past those kept.", tui.ToneDim)
			}
			outcome.Made, outcome.MadeWhat = filepath.Clean(one.GetPath()), "Archive"
		})
		if outcome.Err == nil && done == nil {
			outcome.Err = errors.New("The backup ended without a result.")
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
				out.Line(fmt.Sprintf("All %s match the backup.", strs.Count(int(one.GetFiles()), "file")), tui.ToneGood)
				return
			}
			for _, problem := range done.GetProblems() {
				out.Line(problem, tui.ToneBad)
			}
			outcome.Problems = true
		})
	}, a.load)
}

// signerWords describes who signed a backup in lowercase words that fit inside a sentence.
func signerWords(signer string) string {
	switch signer {
	case "own":
		return "signed by this installation"
	case "trusted":
		return "signed by a trusted installation"
	case "other":
		return "signed by another installation"
	case "forged":
		return "invalid signature"
	}
	return "not signed"
}

// tone returns the line tone for a backup signer: good for this installation or a trusted installation, a warning for any other signer.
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

// Checks every database on a job page. Damaged ones are offered a repair from the snapshots
func (a *archives) check(mend bool) tea.Cmd {
	title := "Check databases"
	if mend {
		title = "Repair databases"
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
				out.Line("All databases passed the checks.", tui.ToneGood)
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
					out.Line(fmt.Sprintf("%s (%s) is damaged: %s The snapshot %s holds a good copy.", d.GetTitle(), filepath.Clean(d.GetPath()),
						d.GetProblem(), d.GetCopy()), tui.ToneBad)
				default:
					out.Line(fmt.Sprintf("%s (%s) is damaged: %s No snapshot holds a good copy.", d.GetTitle(), filepath.Clean(d.GetPath()),
						d.GetProblem()), tui.ToneBad)
				}
			}
			if !mend {
				outcome.Next = &tui.Next{Label: "repair", Run: func() tea.Cmd { return a.check(true) }}
			}
		})
	}, nil)
}
