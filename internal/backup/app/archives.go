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

// Extra action row indices appended after the archive list.
const (
	rowTake = iota
	rowImport
	rowCheck
	rowSnapshots
	rows
)

// archives renders the archive list and action rows for creating, restoring, verifying, and checking backups.
type archives struct {
	kit      *tui.Kit
	service  backupv1connect.BackupServiceClient
	profiles profilev1connect.ProfileServiceClient
	hub      *cards.Hub
	list     *cards.List
	listed   *backupv1.ArchivesResponse
	loaded   bool
	err      error
	// reading tracks the active busy indicator ID while loading archives.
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
				a.reading = a.hub.Busy("Loading archives...")
				return a.load()
			},
		},
	})
	a.list.ToggleDetail()
	hub, cmd := a.kit.Show(Screen, a.list)
	a.hub = hub
	a.reading = a.hub.Busy("Loading archives...")
	return tea.Batch(cmd, a.load())
}

// archives returns the currently loaded archive list.
func (a *archives) archives() []*backupv1.Archive {
	return a.listed.GetArchives()
}

// at returns the archive at row i, or nil for trailing action rows.
func (a *archives) at(i int) *backupv1.Archive {
	if i < 0 || i >= len(a.archives()) {
		return nil
	}
	return a.archives()[i]
}

// extra maps trailing row index i to its action constant.
func (a *archives) extra(i int) int {
	return min(max(i-len(a.archives()), 0), rows-1)
}

// scheduleFacts returns folder and schedule status facts for the create-backup row.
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

// reason returns the display label for a backup creation reason.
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

// signer returns a styled trust label for a backup signature status.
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

// cells formats the table columns for an archive row: timestamp, reason, size, and signer.
func (a *archives) cells(one *backupv1.Archive) []string {
	t := a.kit.Env.Theme
	if one.GetProblem() != "" {
		return []string{one.GetName(), "", "", render.Warm("Unreadable", t)}
	}
	return []string{strs.Relative(one.GetMade().AsTime()), render.Dim(reason(one.GetReason()), t), strs.Size(float64(one.GetSize())),
		a.signer(one.GetSigner())}
}

// detail returns the detail text shown under an unreadable archive.
func (a *archives) detail(one *backupv1.Archive) []string {
	if one.GetProblem() != "" {
		return []string{render.Warm(strs.Full(one.GetProblem()), a.kit.Env.Theme)}
	}
	return nil
}

// facts returns metadata facts for the selected archive.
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

// load fetches the archive list asynchronously and clears the loading indicator.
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

// menu opens the action picker for the selected archive.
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

// restore prompts for target backup parts and starts the restore job.
func (a *archives) restore(path, title string, profiles []string, shared bool) tea.Cmd {
	r := &restoring{kit: a.kit, hub: a.hub, service: a.service, title: title, request: &backupv1.RestoreRequest{Path: path},
		ended: a.load}
	return pickParts(r, profiles, shared)
}

// pickParts prompts for which parts to restore, an optional target profile name, and confirmation.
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
				return confirm(r, "Restore "+name+" as "+text+"?")
			})
		case choice.ID == "shared":
			r.request.Common = true
			return confirm(r, "Restore shared data?")
		}
		return confirm(r, "Restore everything in "+r.title+"?")
	})
}

// confirm displays the final restore confirmation prompt.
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

// bring prompts for a local archive file path, verifies it, and starts the restore flow.
func (a *archives) bring() tea.Cmd {
	field := cards.Field{ID: "file", Label: "Archive", Path: cards.PathFile, Required: true}
	return a.kit.Ask(a.hub, "Restore file", field, "Next", func(text string) tea.Cmd {
		note := a.hub.Busy("Reading archive...")
		return tui.Call(a.hub, func() (*backupv1.Done, error) {
			return verified(a.kit, a.service, &backupv1.VerifyRequest{Path: text})
		}, func(done *backupv1.Done) tea.Cmd {
			a.hub.Over(note)
			if len(done.GetProblems()) > 0 && done.GetSigner() != "other" && done.GetSigner() != "unsigned" {
				return a.hub.Fail("Archive is damaged: " + strings.Join(done.GetProblems(), " "))
			}
			one := done.GetArchive()
			return a.restore(one.GetPath(), one.GetName(), one.GetProfiles(), one.GetShared())
		})
	})
}

// verified streams a Verify call to completion and returns its Done result.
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
		return nil, errors.New("Verification ended without a result.")
	}
	return done, nil
}

// take opens a form to configure and create a new backup archive.
func (a *archives) take() tea.Cmd {
	note := a.hub.Busy("Loading profiles...")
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

// create runs a Create backup job and outputs the resulting archive path.
func (a *archives) create(request *backupv1.CreateRequest) tea.Cmd {
	return a.kit.Job(a.hub, "Create backup", func(out tui.Output) tui.Outcome {
		out.Status("Starting backup")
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
				out.Line("Removed "+strs.Count(pruned, "older archive")+" beyond retention limit.", tui.ToneDim)
			}
			outcome.Made, outcome.MadeWhat = filepath.Clean(one.GetPath()), "Archive"
		})
		if outcome.Err == nil && done == nil {
			outcome.Err = errors.New("Backup ended without a result.")
		}
		return outcome
	}, a.load)
}

// verify runs a Verify job for the selected archive.
func (a *archives) verify(one *backupv1.Archive) tea.Cmd {
	return a.kit.Job(a.hub, "Verify "+one.GetName(), func(out tui.Output) tui.Outcome {
		out.Status("Reading archive")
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

// signerWords returns the lowercase signature status description.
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

// tone returns Good for owned or trusted signers, and Warn otherwise.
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

// check runs database integrity checks and offers repair from snapshots when damage is found.
func (a *archives) check(mend bool) tea.Cmd {
	title := "Check databases"
	if mend {
		title = "Repair databases"
	}
	return a.kit.Job(a.hub, title, func(out tui.Output) tui.Outcome {
		out.Status("Checking databases")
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
					out.Line(fmt.Sprintf("%s was damaged and has been restored from snapshot %s.", d.GetTitle(), d.GetRestored()), tui.ToneGood)
				case d.GetFailure() != "":
					out.Line(fmt.Sprintf("%s is damaged and could not be restored: %s", d.GetTitle(), d.GetFailure()), tui.ToneBad)
				case d.GetCopy() != "":
					out.Line(fmt.Sprintf("%s (%s) is damaged: %s Snapshot %s contains a valid copy.", d.GetTitle(), filepath.Clean(d.GetPath()),
						d.GetProblem(), d.GetCopy()), tui.ToneBad)
				default:
					out.Line(fmt.Sprintf("%s (%s) is damaged: %s No snapshot contains a valid copy.", d.GetTitle(), filepath.Clean(d.GetPath()),
						d.GetProblem()), tui.ToneBad)
				}
			}
			if !mend {
				outcome.Next = &tui.Next{Label: "repair", Run: func() tea.Cmd { return a.check(true) }}
			}
		})
	}, nil)
}
